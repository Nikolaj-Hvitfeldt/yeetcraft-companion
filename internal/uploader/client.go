package uploader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Disposition is what the uploader must do with a batch after one send.
type Disposition int

const (
	// Acknowledged: HTTP 200 with per-event results.
	Acknowledged Disposition = iota
	// Retry: nothing acknowledged; resend the same batchId and body later.
	Retry
	// Pause: credentials or endpoint configuration are wrong; stop all
	// uploads until an operator retries.
	Pause
	// Review: HTTP 409 conflict; members need a person.
	Review
	// Reject: permanent rejection of the request as sent; quarantine.
	Reject
)

func (d Disposition) String() string {
	switch d {
	case Acknowledged:
		return "acknowledged"
	case Retry:
		return "retry"
	case Pause:
		return "paused"
	case Review:
		return "needs_review"
	case Reject:
		return "failed"
	default:
		return "unknown"
	}
}

// Local transport codes recorded when no server error code exists.
const (
	CodeNetworkTimeout     = "network_timeout"
	CodeNetworkError       = "network_error"
	CodeInterrupted        = "interrupted"
	CodeInvalidResponse    = "invalid_response"
	CodeUnexpectedRedirect = "unexpected_redirect"
)

// SendResult is the classified outcome of one POST.
type SendResult struct {
	Disposition   Disposition
	HTTPStatus    int
	Code          string
	Message       string
	RetryAfter    time.Duration
	HasRetryAfter bool
	Response      *BatchResponse
}

// ErrInsecureBaseURL is returned for a non-HTTPS base URL on a non-loopback host.
var ErrInsecureBaseURL = errors.New("upload base URL must use https (plain http is only allowed for localhost)")

// ErrInvalidBaseURL is returned for a base URL that cannot carry a credential safely.
var ErrInvalidBaseURL = errors.New("invalid upload base URL")

// Client posts batches to the v1 ingest route. It never logs or echoes the
// credential, and it does not follow redirects (X-API-Key is a custom header
// that Go would forward to the redirect target).
type Client struct {
	endpoint  string
	apiKey    string
	userAgent string
	http      *http.Client
}

// NewClient validates baseURL (scheme and host only, no credentials, query,
// or fragment) and builds a client with a whole-request timeout.
func NewClient(baseURL, apiKey string, timeout time.Duration, userAgent string) (*Client, error) {
	endpoint, err := EndpointURL(baseURL)
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		return nil, errors.New("upload credential is empty")
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 30 * time.Second,
		MaxIdleConns:        2,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &Client{
		endpoint:  endpoint,
		apiKey:    apiKey,
		userAgent: userAgent,
		http: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// EndpointURL joins a validated base URL with the v1 ingest path.
func EndpointURL(baseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: expected scheme://host[:port][/prefix]", ErrInvalidBaseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: credentials, query strings, and fragments are not allowed", ErrInvalidBaseURL)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return "", ErrInsecureBaseURL
		}
	default:
		return "", fmt.Errorf("%w: scheme must be https", ErrInvalidBaseURL)
	}
	return strings.TrimRight(u.String(), "/") + EndpointPath, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Endpoint returns the ingest URL (no credentials; safe to print).
func (c *Client) Endpoint() string {
	return c.endpoint
}

// Send posts body once and classifies the response per the contract's
// acknowledgement and retry tables. now resolves HTTP-date Retry-After values.
func (c *Client) Send(ctx context.Context, body []byte, now time.Time) SendResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return SendResult{Disposition: Retry, Code: CodeNetworkError, Message: "could not build request"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return classifyTransportError(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		result := classifyTransportError(ctx, err)
		result.HTTPStatus = resp.StatusCode
		return result
	}

	status := resp.StatusCode
	if status == http.StatusOK {
		var decoded BatchResponse
		if len(raw) > MaxBodyBytes || json.Unmarshal(raw, &decoded) != nil {
			return SendResult{Disposition: Retry, HTTPStatus: status, Code: CodeInvalidResponse, Message: "200 response body is not a batch response"}
		}
		return SendResult{Disposition: Acknowledged, HTTPStatus: status, Response: &decoded}
	}

	code, message := decodeError(raw, status)
	result := SendResult{HTTPStatus: status, Code: code, Message: message}
	if after, ok := parseRetryAfter(resp.Header.Get("Retry-After"), now); ok {
		result.RetryAfter, result.HasRetryAfter = after, true
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		result.Disposition = Pause
	case status >= 300 && status < 400:
		result.Disposition = Pause
		result.Code = CodeUnexpectedRedirect
		result.Message = "server answered with a redirect; check YEETCRAFT_API_BASE_URL"
	case status == http.StatusConflict:
		result.Disposition = Review
	case status == http.StatusTooManyRequests:
		result.Disposition = Retry
	case status >= 500:
		result.Disposition = Retry
	case status == http.StatusRequestTimeout, status == http.StatusTooEarly,
		status == http.StatusNotFound, status == http.StatusMethodNotAllowed:
		// No acknowledgement stored; the route may not be deployed yet
		// (404/405) or the server gave up waiting. Safe to resend later.
		result.Disposition = Retry
	default:
		// 400, 413, 415, 422 and any other 4xx: the request as sent will
		// never be accepted. Do not blind-retry.
		result.Disposition = Reject
	}
	return result
}

func classifyTransportError(ctx context.Context, err error) SendResult {
	if ctx.Err() != nil {
		return SendResult{Disposition: Retry, Code: CodeInterrupted, Message: "upload interrupted by shutdown"}
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return SendResult{Disposition: Retry, Code: CodeNetworkTimeout, Message: "request timed out (server may be cold-starting)"}
	}
	return SendResult{Disposition: Retry, Code: CodeNetworkError, Message: "connection failed or was reset"}
}

func decodeError(raw []byte, status int) (string, string) {
	fallback := "http_" + strconv.Itoa(status)
	var envelope ErrorResponse
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error.Code == "" {
		return fallback, http.StatusText(status)
	}
	code := envelope.Error.Code
	if len(code) > 64 {
		code = fallback
	}
	return code, envelope.Error.Message
}

// parseRetryAfter accepts delta-seconds or an HTTP-date.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		if secs > int64((24 * time.Hour).Seconds()) {
			secs = int64((24 * time.Hour).Seconds())
		}
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		d := at.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

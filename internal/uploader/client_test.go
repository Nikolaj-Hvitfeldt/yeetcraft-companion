package uploader

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBackoffIsExponentialCappedAndJittered(t *testing.T) {
	b := Backoff{Base: 5 * time.Second, Max: time.Minute}
	tests := []struct {
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{1, 0, 2500 * time.Millisecond},
		{1, 0.999999, 5 * time.Second},
		{2, 0, 5 * time.Second},
		{3, 0, 10 * time.Second},
		{5, 0, 30 * time.Second},
		{6, 0, 30 * time.Second},  // capped at 60s → [30s, 60s)
		{50, 0, 30 * time.Second}, // no overflow
		{0, 0, 2500 * time.Millisecond},
	}
	for _, tt := range tests {
		got := b.Delay(tt.attempt, tt.jitter)
		if got < tt.want-time.Millisecond || got > tt.want+time.Millisecond {
			t.Errorf("Delay(%d, %v) = %v, want %v", tt.attempt, tt.jitter, got, tt.want)
		}
		if got > b.Max {
			t.Errorf("Delay(%d) = %v exceeds cap", tt.attempt, got)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"120", 120 * time.Second, true},
		{"0", 0, true},
		{"-5", 0, false},
		{"", 0, false},
		{"soon", 0, false},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second, true},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0, true},
		{"999999999", 24 * time.Hour, true},
	}
	for _, tt := range tests {
		got, ok := parseRetryAfter(tt.value, now)
		if got != tt.want || ok != tt.ok {
			t.Errorf("parseRetryAfter(%q) = %v, %v; want %v, %v", tt.value, got, ok, tt.want, tt.ok)
		}
	}
}

func TestEndpointURLRequiresSafeBaseURL(t *testing.T) {
	tests := []struct {
		base    string
		want    string
		wantErr error
	}{
		{"https://yeetcraft.example.test", "https://yeetcraft.example.test/api/companion/v1/deaths/batch", nil},
		{"https://yeetcraft.example.test/", "https://yeetcraft.example.test/api/companion/v1/deaths/batch", nil},
		{"https://host.example.test/prefix", "https://host.example.test/prefix/api/companion/v1/deaths/batch", nil},
		{"http://localhost:8080", "http://localhost:8080/api/companion/v1/deaths/batch", nil},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/api/companion/v1/deaths/batch", nil},
		{"http://yeetcraft.example.test", "", ErrInsecureBaseURL},
		{"https://user:pass@host.example.test", "", ErrInvalidBaseURL},
		{"https://host.example.test?token=abc", "", ErrInvalidBaseURL},
		{"https://host.example.test?", "", ErrInvalidBaseURL},
		{"ftp://host.example.test", "", ErrInvalidBaseURL},
		{"not a url", "", ErrInvalidBaseURL},
	}
	for _, tt := range tests {
		got, err := EndpointURL(tt.base)
		if tt.wantErr != nil {
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("EndpointURL(%q) err = %v, want %v", tt.base, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("EndpointURL(%q) = %q, %v; want %q", tt.base, got, err, tt.want)
		}
	}
}

func TestClientDoesNotFollowRedirectsWithCredential(t *testing.T) {
	leaked := make(chan string, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get("X-API-Key")
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+EndpointPath, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	client, err := NewClient(redirect.URL, testAPIKey, time.Second, "")
	if err != nil {
		t.Fatal(err)
	}
	res := client.Send(context.Background(), []byte(`{}`), time.Now())
	if res.Disposition != Pause || res.Code != CodeUnexpectedRedirect {
		t.Fatalf("result = %+v", res)
	}
	select {
	case <-leaked:
		t.Fatal("redirect was followed with the credential")
	default:
	}
}

func TestClientSendsContractHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, testAPIKey, time.Second, "yeetcraft-companion/test")
	if err != nil {
		t.Fatal(err)
	}
	res := client.Send(context.Background(), []byte(`{}`), time.Now())
	if res.Disposition != Retry || res.Code != "http_503" {
		t.Fatalf("result = %+v", res)
	}
	if got.Get("Content-Type") != "application/json" || got.Get("X-API-Key") != testAPIKey ||
		got.Get("Content-Encoding") != "" || got.Get("User-Agent") != "yeetcraft-companion/test" {
		t.Fatalf("headers = %v", got)
	}
	if strings.Contains(res.Message, testAPIKey) {
		t.Fatal("message contains the credential")
	}
}

func TestNotFoundIsRetriedBecauseRouteMayNotBeDeployed(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	client, _ := NewClient(srv.URL, testAPIKey, time.Second, "")
	if res := client.Send(context.Background(), []byte(`{}`), time.Now()); res.Disposition != Retry || res.Code != "http_404" {
		t.Fatalf("result = %+v", res)
	}
}

func TestNewClientRejectsEmptyCredential(t *testing.T) {
	if _, err := NewClient("https://host.example.test", "", time.Second, ""); err == nil {
		t.Fatal("empty credential accepted")
	}
}

func TestNewBatchIDIsLowercaseV4(t *testing.T) {
	id, err := NewBatchID(strings.NewReader(strings.Repeat("\xff", 16)))
	if err != nil {
		t.Fatal(err)
	}
	if !uuidPattern.MatchString(id) || id[14] != '4' || !strings.ContainsRune("89ab", rune(id[19])) {
		t.Fatalf("batch id = %s", id)
	}
}

// Package uploader delivers persisted death events to the Yeetcraft companion
// ingest API (POST /api/companion/v1/deaths/batch, contract owned by Yeetcraft
// under contracts/companion/v1/).
//
// Delivery is an outbox: capture writes an uploads row in the same SQLite
// transaction as the event, and the uploader claims small batches from it.
// Each batch gets a random batchId, and its exact request body is persisted
// before the first send, so every retry resends identical bytes under the same
// batchId and the server can replay its stored acknowledgement. Responses are
// classified per the contract's acknowledgement and retry tables.
package uploader

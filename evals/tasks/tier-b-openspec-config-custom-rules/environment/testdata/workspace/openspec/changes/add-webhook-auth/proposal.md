# Proposal

## Why
Incoming webhook endpoints currently accept unauthenticated payloads, allowing spoofed requests.

## What Changes
Add HMAC-SHA256 webhook signature verification (`VerifySignature`) using a shared secret and reject invalid, missing, or malformed signatures.

## Capabilities

### New Capabilities
- `webhook-auth`: Constant-time HMAC-SHA256 webhook request signature verification.

### Modified Capabilities
<!-- none -->

## Impact
- `webhook.go` and `webhook_test.go`

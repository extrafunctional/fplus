// Package api is a client of f+'s server (exfun.app): the DST API
// (docs/api.md), the sign-in it needs, and the few wire types they share.
//
// A request carries "Authorization: Bearer <token>": a GitHub token from
// `fplus login`, or a DST token (dstt_..., EXFUN_DST_TOKEN).
package api

import (
	"fmt"
)

// LoginInfo tells the CLI how to sign in.
type LoginInfo struct {
	// The GitHub App's client ID, for the device flow.
	GitHubClientID string `json:"github_client_id"`
}

// ImagePart is the size of each part of a pushed image but its last.
// (16 MB: a part crosses Cloudflare from the edge to the team's object,
// which takes at most 32 MB a call, headers and all.)
const ImagePart = 16 << 20

// Error is the body of every response with a 4xx or 5xx status.
type Error struct {
	Message string `json:"error"`
}

// StatusError is an error response from the server.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("fplusd: %d: %s", e.Status, e.Message)
}

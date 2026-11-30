package libra

import (
	"context"
	"errors"
	"net/http"
)

// SignResult is the outcome of one daily check-in through the open API
// (POST /api/v1/me/sign). The endpoint only promises that "签到会改变金币 /
// 经验" and does not fix the payload fields, so every number here may stay zero
// and the card must render without them.
type SignResult struct {
	// Already reports today as already claimed (HTTP 409 conflict).
	Already bool
	Coins   int
	Streak  int
	Balance int
}

// SignIn claims today's check-in with the OAuth token (scope write:economy).
//
// A 409 conflict is the documented "already signed" answer and is reported as
// Already, not as an error: the check-in has to stay idempotent.
func (c *Client) SignIn(ctx context.Context) (SignResult, error) {
	var out struct {
		Coins   int `json:"coins"`
		Streak  int `json:"streak"`
		Balance int `json:"balance"`
	}
	// The endpoint takes no request body; an empty JSON object would be a
	// different request than the documented one.
	err := c.postEmpty(ctx, "/api/v1/me/sign", &out)

	var apiErr *APIError
	switch {
	case err == nil:
		return SignResult{Coins: out.Coins, Streak: out.Streak, Balance: out.Balance}, nil
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict:
		return SignResult{Already: true}, nil
	default:
		return SignResult{}, err
	}
}

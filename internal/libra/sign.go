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
	// Already reports today as already claimed. The live endpoint answers
	// 200 {"ok":true,"alreadySigned":true,"coins":0,...} for a repeat call even
	// though the documentation describes a 409 conflict; both mean the same
	// thing, so both are reported here.
	Already bool
	Coins   int
	Streak  int
	Balance int
}

// SignIn claims today's check-in with the OAuth token (scope write:economy).
//
// A repeat call must stay a success, not an error: the day being already
// claimed is reported as Already (see the field comment for the two shapes the
// server uses).
func (c *Client) SignIn(ctx context.Context) (SignResult, error) {
	var out struct {
		Already bool `json:"alreadySigned"`
		Coins   int  `json:"coins"`
		Streak  int  `json:"streak"`
		Balance int  `json:"balance"`
	}
	// The endpoint takes no request body; an empty JSON object would be a
	// different request than the documented one.
	err := c.postEmpty(ctx, "/api/v1/me/sign", &out)

	var apiErr *APIError
	switch {
	case err == nil:
		return SignResult{Already: out.Already, Coins: out.Coins, Streak: out.Streak, Balance: out.Balance}, nil
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict:
		return SignResult{Already: true}, nil
	default:
		return SignResult{}, err
	}
}

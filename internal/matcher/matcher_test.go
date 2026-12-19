package matcher

import (
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
)

func TestMatchRouteAndTieBreaking(t *testing.T) {
	req := &RequestData{
		Method: "POST",
		Path:   "/v1/payments/merchant-42",
		Query:  map[string]string{"currency": "USD"},
		Headers: map[string]string{
			"x-api-key":  "dev-123",
			"x-trace-id": "abcdef-1234",
			"x-env":      "staging",
		},
		BodyJSON: map[string]any{
			"amount": float64(25000),
			"method": "CARD",
		},
	}

	low := &domain.Route{
		ID:       "payments-create",
		Priority: 0,
		Match: domain.MatchConfig{
			Method: "POST",
			Path:   "/v1/payments/:merchantId",
			Headers: map[string]string{
				"x-api-key":  "*",
				"x-trace-id": "~/^[a-f0-9-]+$/",
				"x-env":      "!prod",
			},
			Query:    map[string]string{"currency": "USD"},
			BodyJSON: map[string]any{"method": "CARD"},
		},
	}

	high := &domain.Route{
		ID:       "payments-create-high-value",
		Priority: 10,
		Match: domain.MatchConfig{
			Method: "POST",
			Path:   "/v1/payments/:merchantId",
			When:   "req.body.amount > 10000",
		},
	}

	wild := &domain.Route{
		ID:       "payments-wild",
		Priority: 0,
		Match: domain.MatchConfig{
			Method: "ANY",
			Path:   "/v1/payments/*",
		},
	}

	resLow, ok := MatchRoute(low, req, false)
	if !ok {
		t.Fatalf("expected low route to match")
	}
	if resLow.Params["merchantId"] != "merchant-42" {
		t.Fatalf("param merchantId = %q, want merchant-42", resLow.Params["merchantId"])
	}

	resHigh, ok := MatchRoute(high, req, false)
	if !ok {
		t.Fatalf("expected high route to match")
	}
	if !resHigh.Score.BetterThan(resLow.Score) {
		t.Fatalf("expected high priority route to beat low priority route")
	}

	resWild, ok := MatchRoute(wild, req, false)
	if !ok {
		t.Fatalf("expected wildcard route to match")
	}
	if resWild.Params["*"] != "merchant-42" {
		t.Fatalf("wildcard param = %q, want merchant-42", resWild.Params["*"])
	}
	if !resLow.Score.BetterThan(resWild.Score) {
		t.Fatalf("expected param route to beat wildcard route at equal priority")
	}
}

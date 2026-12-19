package expr

import "testing"

func TestCompileAndEval(t *testing.T) {
	env := map[string]any{
		"req": map[string]any{
			"method": "POST",
			"path":   "/v1/payments/merchant-42",
			"headers": map[string]string{
				"x-api-key": "secret",
				"x-tenant":  "store-a",
			},
			"body": map[string]any{
				"amount":       float64(25000),
				"currency":     "USD",
				"callback_url": "http://localhost:8080/webhooks",
				"email":        "alice@example.local",
				"dry_run":      false,
			},
		},
		"steps": map[string]any{
			"auth": map[string]any{
				"status": 200,
				"error":  "",
				"body":   map[string]any{"access_token": "tok_123"},
			},
			"1": map[string]any{
				"status": 502,
				"error":  "",
			},
		},
	}

	tests := []struct {
		name    string
		source  string
		want    bool
		wantErr bool
	}{
		{"empty expression", "", true, false},
		{"numeric comparison true", "req.body.amount > 10000", true, false},
		{"numeric comparison false", "req.body.amount > 50000", false, false},
		{"compound logical", `req.body.amount >= 10000 && req.headers["x-tenant"] in ["store-a", "store-b"]`, true, false},
		{"string suffix", `req.body.email endsWith "@example.local"`, true, false},
		{"step status success", "steps.auth.status == 200 && steps.auth.error == ''", true, false},
		{"step error branch", `steps.auth.status >= 400 || steps.auth.error != ""`, false, false},
		{"numeric step index", `steps["1"].status >= 400`, true, false},
		{"missing nested field comparison returns false safely", "req.body.nonexistent > 100", false, false},
		{"syntax error", "req.body.amount >>> 10", false, true},
		{"non-bool literal rejected at compile", "1 + 1", false, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := Compile(tc.source)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected compile error for %q, got nil", tc.source)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected compile error: %v", err)
			}
			got, err := prog.Eval(env)
			if err != nil {
				t.Fatalf("unexpected eval error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Eval(%q) = %v, want %v", tc.source, got, tc.want)
			}
		})
	}
}

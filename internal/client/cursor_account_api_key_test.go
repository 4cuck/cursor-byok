package client

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// jwtOfType builds a minimal unsigned JWT carrying only a "type" claim, enough
// for cursoraccount.JWTTokenType (which apiKeyManageBlock reads) to classify it.
func jwtOfType(t *testing.T, tokenType string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{"type": tokenType, "sub": "user_test"})
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + header + "." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

// A desktop session token is the only kind Cursor lets manage user API keys, so
// it must never be blocked up front; a web cookie session may list but not mint;
// an api_key_token session may do neither.
func TestApiKeyManageBlockByTokenType(t *testing.T) {
	cases := []struct {
		tokenType string
		create    bool
		wantCode  string // "" means allowed through (nil error)
	}{
		{"session", true, ""},
		{"session", false, ""},
		{"web", false, ""}, // web may LIST
		{"web", true, errCodeMintRequiresSession},
		{"api_key_token", false, errCodeManageRequiresSession},
		{"api_key_token", true, errCodeManageRequiresSession},
		{"", true, ""},        // unknown / non-JWT: let the live call decide
		{"session", true, ""}, // sanity
	}
	for _, tc := range cases {
		err := apiKeyManageBlock(jwtOfType(t, tc.tokenType), tc.create)
		if tc.wantCode == "" {
			if err != nil {
				t.Fatalf("type=%q create=%v: want allowed, got %v", tc.tokenType, tc.create, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
			t.Fatalf("type=%q create=%v: want code %q, got %v", tc.tokenType, tc.create, tc.wantCode, err)
		}
	}

	// A non-JWT raw value must also pass through (empty type).
	if err := apiKeyManageBlock("Bearer not-a-jwt", true); err != nil {
		t.Fatalf("non-jwt authorization should be allowed through, got %v", err)
	}
}

// When the token type could not be read up front, the live DashboardService
// rejection must still be upgraded to the coded, actionable error.
func TestMapCursorAPIKeyError(t *testing.T) {
	riskByCode := &cursorDashboardRPCError{
		StatusCode:     http.StatusBadRequest,
		Code:           "invalid_argument",
		ErrorEnum:      "ERROR_BAD_REQUEST",
		Title:          "Bad Request",
		Detail:         "We could not run a security check in this browser.",
		AdditionalCode: "CREDENTIAL_MINT_RISK_REJECTED",
	}
	if got := mapCursorAPIKeyError(riskByCode, true); got == nil || !strings.Contains(got.Error(), errCodeMintRequiresSession) {
		t.Fatalf("risk gate (by code) should map to %q, got %v", errCodeMintRequiresSession, got)
	}
	// The risk gate is a create-only concern; listing should pass it through.
	if got := mapCursorAPIKeyError(riskByCode, false); got != riskByCode {
		t.Fatalf("risk gate must not be remapped for list, got %v", got)
	}

	permission := &cursorDashboardRPCError{
		StatusCode: http.StatusForbidden,
		Code:       "permission_denied",
		ErrorEnum:  "ERROR_NOT_HIGH_ENOUGH_PERMISSIONS",
		Detail:     "API key sessions cannot manage sessions, API keys or service accounts.",
	}
	for _, create := range []bool{true, false} {
		if got := mapCursorAPIKeyError(permission, create); got == nil || !strings.Contains(got.Error(), errCodeManageRequiresSession) {
			t.Fatalf("permission gate (create=%v) should map to %q, got %v", create, errCodeManageRequiresSession, got)
		}
	}

	// An unrelated permission error (e.g. team admin restriction) must pass
	// through untouched so it is not mislabeled as an API-key-session problem.
	adminOnly := &cursorDashboardRPCError{
		StatusCode: http.StatusForbidden,
		Code:       "permission_denied",
		Detail:     "Only admins can edit usage settings.",
	}
	if got := mapCursorAPIKeyError(adminOnly, true); got != adminOnly {
		t.Fatalf("unrelated permission error must pass through, got %v", got)
	}

	// A non-dashboard error passes through unchanged.
	plain := errPlanAuthRejected
	if got := mapCursorAPIKeyError(plain, true); got != plain {
		t.Fatalf("non-dashboard error must pass through, got %v", got)
	}
}

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func auditCount(t *testing.T, h *harness, action, target string) int {
	t.Helper()
	var n int
	if err := h.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = ? AND target = ? AND result = 'ok'", action, target).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestClientAccountTooLarge: a create that would push the account over its size limit is refused with a 422.
func TestClientAccountTooLarge(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	h.deps.Clients.SetMaxAccountJWT(1)
	resp, body := do(t, http.MethodPost, base+"/clients", `{"name":"big"}`, csrfH)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "too large") {
		t.Fatalf("create over the limit: %d %s", resp.StatusCode, body)
	}
}

// TestGrantLimits: a client takes 256 grants and refuses 257 (422); an HTTP token still refuses 65.
func TestGrantLimits(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	grants := func(n int, action, format string) string {
		var parts []string
		for i := range n {
			parts = append(parts, fmt.Sprintf(`{"action":%q,"subject":%q}`, action, fmt.Sprintf(format, i)))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	durable := func(n int) string {
		var parts []string
		for i := range n {
			parts = append(parts, fmt.Sprintf(`{"action":"durable","subject":"evt.sub%d.item.>","name":"sub%d"}`, i, i))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	if resp, body := do(t, http.MethodPost, base+"/clients", `{"name":"many","grants":`+durable(256)+`}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Fatalf("client with 256 grants: %d %.300s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodPost, base+"/clients", `{"name":"toomany","grants":`+durable(257)+`}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("client with 257 grants: %d %.300s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"tok","grants":`+grants(65, "publish", "evt.ci.t%d.>")+`}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("token with 65 grants: %d %.300s", resp.StatusCode, body)
	}
}

// TestDeleteClient: a client record can be deleted only once revoked; the revocation stays in force and the name
// becomes reusable (declarative tooling destroys and re-creates by name).
func TestDeleteClient(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	create := func() Issued {
		t.Helper()
		resp, body := do(t, http.MethodPost, base+"/clients", `{"name":"deployer","grants":[{"action":"publish","subject":"evt.deploy.>"}]}`, csrfH)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create: %d %s", resp.StatusCode, body)
		}
		var iss Issued
		if err := json.Unmarshal([]byte(body), &iss); err != nil {
			t.Fatal(err)
		}
		return iss
	}
	first := create().Client
	id := first.ID

	resp, body := do(t, http.MethodDelete, base+"/clients/"+id, "", csrfH)
	if resp.StatusCode != http.StatusPreconditionFailed || !strings.Contains(body, `"code":"precondition"`) || !strings.Contains(body, "revoke the client first") {
		t.Fatalf("delete active client: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodPost, base+"/clients", `{"name":"deployer"}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate name while the client exists: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodPost, base+"/clients/"+id+"/revoke", "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodDelete, base+"/clients/"+id, "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete revoked client: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, http.MethodGet, base+"/clients/"+id, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get deleted client: %d", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodDelete, base+"/clients/"+id, "", csrfH); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete twice: %d", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodDelete, base+"/clients/zzzzzzzzzz", "", csrfH); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete unknown: %d", resp.StatusCode)
	}

	// The revocation outlives the record and still reaches the APP account.
	var n int
	if err := h.db.R().QueryRow("SELECT COUNT(*) FROM client_revocations WHERE client_id = ? AND user_key = ?", id, first.UserKey).Scan(&n); err != nil || n != 1 {
		t.Fatalf("revocation rows %d %v", n, err)
	}
	spec, err := h.deps.Clients.AppAccountSpec(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	revoked := false
	for _, r := range spec.Revocations {
		revoked = revoked || r.UserKey == first.UserKey
	}
	if !revoked {
		t.Fatalf("user key %s missing from the APP account revocations", first.UserKey)
	}
	if auditCount(t, h, "client.delete", id) != 1 {
		t.Fatal("no client.delete audit entry")
	}

	// The name is free again.
	second := create().Client
	if second.ID == id || second.Name != "deployer" || second.Status != "active" {
		t.Fatalf("re-created client %+v", second)
	}
}

// TestDeleteToken: only revoked or expired tokens can be deleted; the name becomes reusable.
func TestDeleteToken(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	create := func(name string) string {
		t.Helper()
		resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"`+name+`","grants":[{"action":"publish","subject":"evt.ci.>"}]}`, csrfH)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create token: %d %s", resp.StatusCode, body)
		}
		var out struct {
			Token struct {
				ID string `json:"id"`
			} `json:"token"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		return out.Token.ID
	}
	id := create("ci")
	resp, body := do(t, http.MethodDelete, base+"/tokens/"+id, "", csrfH)
	if resp.StatusCode != http.StatusPreconditionFailed || !strings.Contains(body, `"code":"precondition"`) || !strings.Contains(body, "revoke the token first") {
		t.Fatalf("delete active token: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, http.MethodPost, base+"/tokens/"+id+"/revoke", "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if resp, body := do(t, http.MethodDelete, base+"/tokens/"+id, "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete revoked token: %d %s", resp.StatusCode, body)
	}
	if _, body := do(t, http.MethodGet, base+"/tokens", "", nil); strings.Contains(body, id) {
		t.Fatalf("deleted token listed: %s", body)
	}
	if resp, _ := do(t, http.MethodDelete, base+"/tokens/"+id, "", csrfH); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete twice: %d", resp.StatusCode)
	}
	if auditCount(t, h, "token.delete", id) != 1 {
		t.Fatal("no token.delete audit entry")
	}

	// Same name again; an expired (not revoked) token can be deleted too.
	id2 := create("ci")
	if id2 == id {
		t.Fatal("token id reused")
	}
	if err := h.db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), "UPDATE http_tokens SET expires_at = 1 WHERE id = ?", id2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if resp, body := do(t, http.MethodDelete, base+"/tokens/"+id2, "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete expired token: %d %s", resp.StatusCode, body)
	}
}

// TestNeverExpiringToken: never_expires creates a narrow publish-only token without expiry; requests outside the
// qualifying scope get 422 and existing defaults are unchanged.
func TestNeverExpiringToken(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"phone","grants":[{"action":"publish","subject":"evt.ing.phone.*"}],"never_expires":true}`, csrfH)
	if resp.StatusCode != http.StatusCreated || !strings.Contains(body, `"never_expires":true`) || strings.Contains(body, `"expires_at"`) {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var out struct {
		Token struct {
			ID string `json:"id"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	if resp, body := do(t, "POST", h.public.URL+PublicPrefix+"/publish/evt.ing.phone.unlocked", "x", bearer(out.Secret, nil)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, "POST", h.public.URL+PublicPrefix+"/publish/evt.ing.other.unlocked", "x", bearer(out.Secret, nil)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("publish outside the grant: %d", resp.StatusCode)
	}
	if _, body := do(t, http.MethodGet, base+"/tokens", "", nil); !strings.Contains(body, `"never_expires":true`) || !strings.Contains(body, `"status":"active"`) {
		t.Fatalf("list: %s", body)
	}
	if resp, _ := do(t, http.MethodDelete, base+"/tokens/"+out.Token.ID, "", csrfH); resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("delete active never-expiring token: %d", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodPost, base+"/tokens/"+out.Token.ID+"/revoke", "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "POST", h.public.URL+PublicPrefix+"/publish/evt.ing.phone.unlocked", "x", bearer(out.Secret, nil)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", resp.StatusCode)
	}

	for name, c := range map[string]struct{ body, want string }{
		"subscribe grant": {`[{"action":"subscribe","subject":"evt.ing.phone.x"}]`, "only have publish and state grants"},
		"request grant":   {`[{"action":"request","subject":"evt.ing.phone.x"}]`, "only have publish and state grants"},
		"full wildcard":   {`[{"action":"publish","subject":"evt.ing.>"}]`, "may not contain '>'"},
		"wildcard 1-3":    {`[{"action":"publish","subject":"evt.*.phone.x"}]`, "must start with literal"},
		"three tokens":    {`[{"action":"publish","subject":"evt.ing.phone"}]`, "at least 4 tokens"},
		"no grants":       {`[]`, "at least one publish or state grant"},
	} {
		resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"bad","never_expires":true,"grants":`+c.body+`}`, csrfH)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
	}
	resp, body = do(t, http.MethodPost, base+"/tokens", `{"name":"bad","never_expires":true,"expires_in_days":30,"grants":[{"action":"publish","subject":"evt.ing.phone.x"}]}`, csrfH)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "mutually exclusive") {
		t.Fatalf("both fields: %d %s", resp.StatusCode, body)
	}

	// Defaults unchanged: 365 days without never_expires, at most 3650 days.
	resp, body = do(t, http.MethodPost, base+"/tokens", `{"name":"plain","grants":[{"action":"publish","subject":"evt.ing.>"}]}`, csrfH)
	var plain struct {
		Token struct {
			ExpiresAt    time.Time `json:"expires_at"`
			NeverExpires bool      `json:"never_expires"`
		} `json:"token"`
	}
	_ = json.Unmarshal([]byte(body), &plain)
	if left := time.Until(plain.Token.ExpiresAt); resp.StatusCode != http.StatusCreated || plain.Token.NeverExpires || left < 364*24*time.Hour || left > 366*24*time.Hour {
		t.Fatalf("default expiry: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, http.MethodPost, base+"/tokens", `{"name":"long","expires_in_days":3651,"grants":[{"action":"publish","subject":"evt.ing.>"}]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("3651 days: %d", resp.StatusCode)
	}
	var n int
	if err := h.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = 'token.create' AND target = ? AND details LIKE '%\"never_expires\":true%'", out.Token.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit entry with the flag: %d %v", n, err)
	}
}

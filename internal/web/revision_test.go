package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

// An editor that was opened before an agent changed the file must not overwrite the agent's work.
func TestSavingAnEditRefusesAChangedFile(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t)
	auth := WebAuthConfig{Token: "super-secret-web-token-0123456789abcdef", CookieSecret: "distinct-session-cookie-secret-9876543210", BindHost: "127.0.0.1"}
	h := BuildWebHandler(d, auth)
	call := func(method, path string, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer "+auth.Token)
		r.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	want := func(got, code int, what string) {
		t.Helper()
		if got != code {
			t.Fatalf("%s: got %d, want %d", what, got, code)
		}
	}
	code, out := call("POST", "/api/agents", map[string]any{"name": "web", "harness": string(fleet.HarnessScript), "template": "monitor"})
	if code != http.StatusCreated {
		t.Fatalf("create agent: %d %v", code, out)
	}
	code, _ = call("POST", "/api/agents/web/routines", map[string]any{"name": "nightly"})
	want(code, http.StatusCreated, "create routine")
	code, _ = call("PUT", "/api/memory/file", map[string]any{"path": "agents/web.md", "content": "first\n", "expected_revision": ""})
	want(code, http.StatusOK, "create a note that doesn't exist")
	code, _ = call("PUT", "/api/memory/file", map[string]any{"path": "agents/web.md", "content": "mine\n", "expected_revision": ""})
	want(code, http.StatusConflict, "create a note that exists")

	for _, file := range []struct {
		get, put string
		body     map[string]any
	}{
		{"/api/memory/file?path=agents/web.md", "/api/memory/file", map[string]any{"path": "agents/web.md"}},
		{"/api/agents/web/source", "/api/agents/web/source", map[string]any{}},
		{"/api/agents/web/routines/nightly/source", "/api/agents/web/routines/nightly/source", map[string]any{}},
	} {
		_, opened := call("GET", file.get, nil)
		original, _ := opened["content"].(string)
		var saved map[string]any
		save := func(content string, revision any) int {
			file.body["content"] = content
			delete(file.body, "expected_revision")
			if revision != nil {
				file.body["expected_revision"] = revision
			}
			code, out := call("PUT", file.put, file.body)
			saved = out
			return code
		}
		want(save(original+"theirs\n", nil), http.StatusOK, "unconditional save of "+file.put)
		want(save(original+"mine\n", opened["revision"]), http.StatusConflict, "stale save of "+file.put)
		_, now := call("GET", file.get, nil)
		if now["content"] != original+"theirs\n" {
			t.Fatalf("a refused save changed %s to %q", file.get, now["content"])
		}
		want(save(original+"mine\n", now["revision"]), http.StatusOK, "current save of "+file.put)
		want(save(original+"more\n", saved["revision"]), http.StatusOK, "second save in a row of "+file.put)
	}

	_, opened := call("GET", "/api/agents/web/routines/nightly/source", nil)
	code, _ = call("DELETE", "/api/agents/web/routines/nightly", nil)
	want(code, http.StatusOK, "delete routine")
	code, _ = call("PUT", "/api/agents/web/routines/nightly/source", map[string]any{"content": opened["content"], "expected_revision": opened["revision"]})
	want(code, http.StatusConflict, "save a deleted routine")
	code, _ = call("PUT", "/api/agents/web/routines/nightly/source", map[string]any{"content": opened["content"], "expected_revision": ""})
	want(code, http.StatusConflict, "create a routine by saving it")

	// A setting saves over anything, because it touches nothing else. Instructions don't.
	part := func(body map[string]any) map[string]any { d, _ := body["definition"].(map[string]any); return d }
	_, opened = call("GET", "/api/agents/web/source", nil)
	before := part(opened)["instructions_revision"]
	code, _ = call("PATCH", "/api/agents/web", map[string]any{"instructions": "echo theirs", "expected_instructions": before})
	want(code, http.StatusOK, "edit instructions")
	code, _ = call("PATCH", "/api/agents/web", map[string]any{"instructions": "echo mine", "expected_instructions": before})
	want(code, http.StatusConflict, "edit instructions that changed")
	code, out = call("PATCH", "/api/agents/web", map[string]any{"set": map[string]any{"permissions": "read-only"}})
	want(code, http.StatusOK, "change a setting")
	settings, _ := part(out)["settings"].(map[string]any)
	if settings["permissions"] != "read-only" || part(out)["instructions"] != "echo theirs" {
		t.Fatalf("after changing a setting: %v", out)
	}
	for _, bad := range []map[string]any{{"permissions": "everything"}, {"name": "other"}, {"permisions": "read-only"}, {"guardrails": map[string]any{"timeout_secs": 0}}} {
		if code, _ = call("PATCH", "/api/agents/web", map[string]any{"set": bad}); code < 400 || code >= 500 {
			t.Fatalf("%v was accepted with %d", bad, code)
		}
	}
	if _, now := call("GET", "/api/agents/web/source", nil); now["content"] != out["content"] {
		t.Fatalf("a refused setting changed the file to %q", now["content"])
	}

	code, _ = call("POST", "/api/agents/web/routines", map[string]any{"name": "weekly"})
	want(code, http.StatusCreated, "create another routine")
	code, _ = call("PATCH", "/api/agents/web/routines/weekly", map[string]any{"set": map[string]any{"permissions": "full-access"}})
	want(code, http.StatusForbidden, "give a routine more than its agent has")
	code, out = call("PATCH", "/api/agents/web/routines/weekly", map[string]any{"set": map[string]any{"schedule": "0 9 * * 1"}})
	want(code, http.StatusOK, "change a schedule")
	if settings, _ = part(out)["settings"].(map[string]any); settings["schedule"] != "0 9 * * 1" {
		t.Fatalf("after changing a schedule: %v", out)
	}
}

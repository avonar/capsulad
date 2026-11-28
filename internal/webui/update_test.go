package webui

import (
	"net/http"
	"testing"
)

func TestUpdateEndpointsRequireSession(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	for _, path := range []string{"/api/update/check", "/api/update/status"} {
		resp, err := c.Get(env.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: got %d", path, resp.StatusCode)
		}
	}
	resp, err := c.Post(env.ts.URL+"/api/update/apply", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("apply: got %d", resp.StatusCode)
	}
}

func TestUpdateApplyRequiresConfirmation(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	token := csrfToken(t, c, env.ts.URL)
	code, _, _ := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/update/apply", map[string]any{"version": "1.2.3"}, map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusBadRequest {
		t.Fatalf("unconfirmed apply: got %d", code)
	}
}

package webui

import (
	"net/http"
	"testing"
)

func TestRestartDaemonRequiresSession(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	resp, err := c.Post(env.ts.URL+"/api/restart", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestRestartDaemonRejectsSimulatorTarget(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	token := csrfToken(t, c, env.ts.URL)
	// Platform defaults to "test" in newTestEnv? set simulator
	env.srv.Platform = "simulator"
	code, _, _ := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/restart", nil, map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
}

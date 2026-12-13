package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/jobs"
	"microserver/internal/middleware"
	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
)

type sshHTTPRemote struct {
	orchestrator.Remote
}

func (sshHTTPRemote) Run(_ context.Context, cmd string, _ func(string)) (string, error) {
	if cmd == "id -u" {
		return "0", nil
	}
	return "microserver-ssh-install:ready\n", nil
}

func (sshHTTPRemote) Close() error { return nil }

func TestSSHCredentialEndpointsAcceptAuthenticatedHTTP(t *testing.T) {
	a, app := subApp(t)
	a.Auth = &middleware.Auth{Secret: []byte("test key"), TTL: time.Minute}
	token, _, err := a.Auth.Issue(1, "admin")
	if err != nil {
		t.Fatal(err)
	}
	engine := jobs.NewEngine(a.DB, 1)
	a.Orch = orchestrator.New(a.DB, a.Settings, nil, engine)
	a.Orch.Register()
	const fingerprint = "SHA256:kpEa+rw/Uq3zxaYZN8KT501iBtJOIdHG52dFi66EEfQ"
	a.Orch.Connect = func(_ context.Context, s *models.Server) (orchestrator.Remote, string, error) {
		if s.SSHHostKey != fingerprint || s.IPv4 != "8.8.8.8" {
			t.Fatalf("incorrect SSH target or host fingerprint: %s %s", s.IPv4, s.SSHHostKey)
		}
		return sshHTTPRemote{}, fingerprint, nil
	}
	routes := app.Group("/servers", a.Auth.Required(func(id uint) bool { return id == 1 }))
	routes.Post("/attach-ssh", a.AttachSSH)
	routes.Put("/:id/ssh-credentials", a.UpdateAttachedSSH)

	request := func(method, path, body string, authenticated, csrf bool, status int) *http.Response {
		t.Helper()
		req := httptest.NewRequest(method, "http://panel.example"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authenticated {
			req.AddCookie(&http.Cookie{Name: middleware.CookieName, Value: token})
		}
		if csrf {
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		if res.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, res.StatusCode, status)
		}
		if status < 300 && res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: missing no-store", method, path)
		}
		return res
	}

	const attach = `{"ip":"8.8.8.8","ssh_user":"root","ssh_password":"initial","ssh_host_fingerprint":"` + fingerprint + `","replace_existing":true}`
	request("POST", "/servers/attach-ssh", attach, false, false, fiber.StatusUnauthorized)
	request("POST", "/servers/attach-ssh", attach, true, false, fiber.StatusForbidden)
	res := request("POST", "/servers/attach-ssh", attach, true, true, fiber.StatusAccepted)
	var attached struct {
		ServerID uint `json:"server_id"`
	}
	if err := json.NewDecoder(res.Body).Decode(&attached); err != nil || attached.ServerID == 0 {
		t.Fatalf("invalid attachment response: %v", err)
	}
	path := "/servers/" + strconv.FormatUint(uint64(attached.ServerID), 10) + "/ssh-credentials"
	const change = `{"ssh_user":"root","ssh_password":"updated"}`
	request("PUT", path, change, true, false, fiber.StatusForbidden)
	request("PUT", path, change, true, true, fiber.StatusOK)
	var saved models.Server
	if err := a.DB.First(&saved, attached.ServerID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.SSHPassword != "updated" || !saved.SSHAttached {
		t.Fatal("SSH credential update was not persisted")
	}
}

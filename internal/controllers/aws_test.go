package controllers

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/gofiber/fiber/v2"
	"golang.org/x/crypto/ssh"

	"microserver/internal/config"
	"microserver/internal/models"
)

func TestAWSCredentialEndpointsRejectUntrustedTransport(t *testing.T) {
	a := &App{Cfg: &config.Config{}}
	app := fiber.New()
	app.Post("/attach", a.AttachAWS)
	app.Put("/:id/aws-ssh", a.UpdateAWSSSH)
	for _, route := range []struct{ method, path string }{{"POST", "/attach"}, {"PUT", "/1/aws-ssh"}} {
		req := httptest.NewRequest(route.method, route.path, nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("%s accepted a forged TLS header, status %d", route.path, resp.StatusCode)
		}
	}
	app.Get("/proxy", func(c *fiber.Ctx) error {
		peer, _ := netip.AddrFromSlice(c.Context().RemoteIP())
		peer = peer.Unmap()
		a.Cfg.PanelTrustedProxies = []netip.Prefix{netip.PrefixFrom(peer, peer.BitLen())}
		if a.securePanelRequest(c) {
			return c.SendStatus(fiber.StatusNoContent)
		}
		return c.SendStatus(fiber.StatusForbidden)
	})
	for _, proto := range []string{"http", "https"} {
		req := httptest.NewRequest("GET", "/proxy", nil)
		req.Header.Set("X-Forwarded-Proto", proto)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.StatusCode == fiber.StatusNoContent) != (proto == "https") {
			t.Fatalf("trusted proxy with %s got %d", proto, resp.StatusCode)
		}
	}
}

func TestAWSCredentialsAllowPEMAndOpenSSHWithoutPanelDetails(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "temporary test key")
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []*pem.Block{block, {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}} {
		var server models.Server
		input := awsCredentials{SSHKey: string(pem.EncodeToMemory(file))}
		if err := input.apply(&server); err != nil || server.SSHUser != "ubuntu" || server.SSHPrivateKey == "" || server.SSHHostKey != "" || server.XUIPort != 0 {
			t.Fatalf("credential import for %s failed: %v", file.Type, err)
		}
	}
	if err := (awsCredentials{SSHKey: "invalid file"}).apply(&models.Server{}); err == nil {
		t.Fatal("accepted invalid SSH key")
	}
}

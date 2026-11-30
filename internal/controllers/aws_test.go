package controllers

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"golang.org/x/crypto/ssh"

	"microserver/internal/middleware"
	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/providers"
)

func TestAWSCredentialEndpointsValidateKeyOverHTTP(t *testing.T) {
	a := &App{Auth: &middleware.Auth{Secret: []byte("test key"), TTL: time.Minute}}
	token, _, err := a.Auth.Issue(1, "admin")
	if err != nil {
		t.Fatal(err)
	}
	app := fiber.New()
	p := app.Group("", a.Auth.Required(func(id uint) bool { return id == 1 }))
	p.Post("/attach", a.AttachAWS)
	p.Put("/:id/aws-ssh", a.UpdateAWSSSH)
	const body = `{"account_id":1,"ref":"us-east-1/server","identity":"server","ssh_private_key":"invalid file"}`
	for _, route := range []struct{ method, path string }{{"POST", "/attach"}, {"PUT", "/1/aws-ssh"}} {
		if code, _ := call(t, app, route.method, route.path, body); code != fiber.StatusUnauthorized {
			t.Fatalf("%s accepted an unauthenticated request: %d", route.path, code)
		}
		req := httptest.NewRequest(route.method, "http://panel.example"+route.path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		var result struct{ Error string }
		decodeErr := json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if decodeErr != nil || resp.StatusCode != fiber.StatusBadRequest || !strings.Contains(result.Error, "کلید خصوصی SSH نامعتبر است") {
			t.Fatalf("%s did not validate the SSH key over HTTP: %d %q (%v)", route.path, resp.StatusCode, result.Error, decodeErr)
		}
	}
}

func TestLightsailStaticIPPreferencePersistsOnAccount(t *testing.T) {
	a, app := subApp(t)
	a.Orch = &orchestrator.Orchestrator{DB: a.DB}
	app.Put("/providers/:id", a.UpdateProvider)
	app.Post("/providers", a.CreateProvider)
	acc := models.ProviderAccount{Name: "Lightsail", Type: "aws_lightsail", Enabled: true,
		Credentials: `{"access_key_id":"fixture","secret_access_key":"fixture"}`}
	if err := a.DB.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/providers/%d", acc.ID)
	for _, tc := range []struct {
		body    string
		enabled bool
		method  string
	}{
		{`{"lightsail_static_ip_rotation":true}`, true, providers.RotateLightsailStaticIP},
		{`{"name":"renamed"}`, true, providers.RotateLightsailStaticIP},
		{`{"lightsail_static_ip_rotation":false}`, false, providers.RotateStopStart},
	} {
		status, body := call(t, app, "PUT", path, tc.body)
		var view providerView
		if status != 200 || json.Unmarshal([]byte(body), &view) != nil || view.Capabilities.RotateMethod != tc.method {
			t.Fatalf("editing Lightsail preference: status %d, method %q, want %q", status, view.Capabilities.RotateMethod, tc.method)
		}
		if err := a.DB.First(&acc, acc.ID).Error; err != nil || acc.LightsailStaticIPRotation != tc.enabled {
			t.Fatalf("load Lightsail preference: got %v (%v), want %v", acc.LightsailStaticIPRotation, err, tc.enabled)
		}
	}
	status, _ := call(t, app, "POST", "/providers", `{"name":"EC2","type":"aws_ec2","lightsail_static_ip_rotation":true}`)
	if status != fiber.StatusBadRequest {
		t.Fatalf("EC2 accepted the Lightsail preference: %d", status)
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

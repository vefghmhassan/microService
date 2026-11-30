package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/settings"
)

func TestInboundOnReservedPanelPortsIsRefused(t *testing.T) {
	a, app := subApp(t)
	app.Post("/template/inbounds", a.CreateInbound)
	post := func(port string) int {
		body := `{"remark":"x` + port + `","protocol":"vless","port":` + port + `,"settings":"{}","stream_settings":"{\"network\":\"tcp\",\"security\":\"none\"}","sniffing":"{}"}`
		req := httptest.NewRequest("POST", "/template/inbounds", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	for _, p := range []string{"8443", "2096"} {
		if code := post(p); code != 409 {
			t.Fatalf("port %s: %d", p, code)
		}
	}
	a.Settings.Set(map[string]string{settings.XUICFPanelPort: "2053"})
	if code := post("2053"); code != 409 {
		t.Fatalf("configured panel port accepted: %d", code)
	}
	if code := post("2443"); code != 200 {
		t.Fatalf("free port refused: %d", code)
	}
	var n int64
	a.DB.Model(&models.InboundTemplate{}).Where("port = 2443").Count(&n)
	if n != 1 {
		t.Fatal("not saved")
	}
}

func TestAWSUploadToggleQueuesPublicationWithoutSync(t *testing.T) {
	a, app := subApp(t)
	a.Engine = jobs.NewEngine(a.DB, 1)
	a.Engine.Register(orchestrator.KindAWSPublishAll, func(context.Context, *jobs.Run) error { return nil })
	app.Put("/template/inbounds/:id/aws-upload", a.UpdateAWSInboundUpload)
	inbound := models.InboundTemplate{Scope: orchestrator.InboundAWS, Remark: "aws", Family: models.FamilyV4, Protocol: "vless", Port: 443, Enabled: true,
		Settings: `{"clients":[{"id":"template-id"}]}`}
	if err := a.DB.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/template/inbounds/%d/aws-upload", inbound.ID)
	status, body := call(t, app, "PUT", path, `{"upload":true}`)
	var resp struct{ Job models.Job }
	if status != 200 || json.Unmarshal([]byte(body), &resp) != nil || resp.Job.Kind != orchestrator.KindAWSPublishAll {
		t.Fatalf("upload enable: status=%d job=%s", status, resp.Job.Kind)
	}
	var got models.InboundTemplate
	if err := a.DB.First(&got, inbound.ID).Error; err != nil || !got.Upload || got.Settings != inbound.Settings {
		t.Fatalf("upload policy update changed the inbound configuration: %v", err)
	}
	status, body = call(t, app, "PUT", path, `{"upload":false}`)
	resp.Job = models.Job{}
	if status != 200 || json.Unmarshal([]byte(body), &resp) != nil || resp.Job.ID != 0 {
		t.Fatalf("upload disable unexpectedly queued work: status=%d job=%d", status, resp.Job.ID)
	}
}

func TestAWSInboundScopePortValidation(t *testing.T) {
	a, app := subApp(t)
	app.Post("/template/inbounds", a.CreateInbound)
	add := func(scope, family string) int {
		body, err := json.Marshal(inboundInput{Remark: "test", Protocol: "vless", Port: 2444,
			Scope: scope, Family: family, Settings: `{}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{}`})
		if err != nil {
			t.Fatal(err)
		}
		code, result := call(t, app, "POST", "/template/inbounds", string(body))
		if code != 200 {
			t.Log(result)
		}
		return code
	}
	if code := add("default", "both"); code != 200 {
		t.Fatalf("default: %d", code)
	}
	if code := add("aws", "v4"); code != 200 {
		t.Fatalf("AWS same port: %d", code)
	}
	if code := add("aws", "both"); code != 409 {
		t.Fatalf("AWS scope overlap: %d", code)
	}
	if code := add("aws", "v6"); code != 400 {
		t.Fatalf("AWS v6: %d", code)
	}
}

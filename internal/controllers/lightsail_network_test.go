package controllers

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
)

func TestLightsailNetworkProfileValidatesAndReadsBack(t *testing.T) {
	a, app := subApp(t)
	a.Orch = &orchestrator.Orchestrator{DB: a.DB}
	app.Get("/providers/:id/lightsail-network-profile", a.LightsailNetworkProfile)
	app.Put("/providers/:id/lightsail-network-profile", a.SaveLightsailNetworkProfile)
	app.Post("/servers/:id/lightsail-network/apply", a.ApplyLightsailNetwork)

	acc := models.ProviderAccount{Name: "Lightsail", Type: "aws_lightsail", Enabled: true}
	if err := a.DB.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	server := models.Server{ProviderAccountID: acc.ID, AWSIdentity: "fixture", Status: models.ServerStopped}
	if err := a.DB.Create(&server).Error; err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/providers/%d/lightsail-network-profile", acc.ID)
	var profile models.LightsailNetworkProfile
	if status, body := call(t, app, "GET", path, ""); status != fiber.StatusOK || json.Unmarshal([]byte(body), &profile) != nil ||
		profile.Enabled || profile.Ports == nil || len(profile.Ports) != 0 {
		t.Fatalf("new account returned %d %s", status, body)
	}
	for _, body := range []string{
		`{}`,
		`{"enabled":true,"ports":[{"port":65536,"protocol":"tcp"}]}`,
		`{"enabled":true,"ports":[{"port":8443,"protocol":"icmp"}]}`,
	} {
		if status, _ := call(t, app, "PUT", path, body); status != fiber.StatusBadRequest {
			t.Fatalf("invalid request returned %d: %s", status, body)
		}
	}
	valid := `{"enabled":false,"ports":[{"port":8443,"protocol":"TCP"},{"port":80,"protocol":"UDP"},{"port":8443,"protocol":"tcp"}]}`
	if status, body := call(t, app, "PUT", path, valid); status != fiber.StatusOK {
		t.Fatalf("save returned %d %s", status, body)
	}
	want := []models.LightsailPort{{Port: 80, Protocol: "udp"}, {Port: 8443, Protocol: "tcp"}}
	if status, body := call(t, app, "GET", path, ""); status != fiber.StatusOK || json.Unmarshal([]byte(body), &profile) != nil || !slices.Equal(profile.Ports, want) {
		t.Fatalf("saved profile returned %d %s", status, body)
	}
	path = fmt.Sprintf("/servers/%d/lightsail-network/apply", server.ID)
	if status, _ := call(t, app, "POST", path, "{}"); status != fiber.StatusConflict {
		t.Fatalf("disabled profile accepted apply: %d", status)
	}
}

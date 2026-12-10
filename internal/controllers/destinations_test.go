package controllers

import (
	"errors"
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v2"
	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
)

func TestDeleteDestinationWithAdsClaim(t *testing.T) {
	a, app := subApp(t)
	a.Orch = &orchestrator.Orchestrator{DB: a.DB}
	app.Put("/destinations/:id", a.UpdateDestination)
	app.Delete("/destinations/:id", a.DeleteDestination)

	panel := models.Destination{Name: "retired", URL: "http://127.0.0.1:1", Enabled: true}
	if err := a.DB.Create(&panel).Error; err != nil {
		t.Fatal(err)
	}
	state := models.AdsDestinationSync{DestinationID: panel.ID, Claimed: true}
	if err := a.DB.Create(&state).Error; err != nil {
		t.Fatal(err)
	}
	path := "/destinations/" + jsonNum(panel.ID)

	assertStatus := func(method, path, body string, want int) {
		t.Helper()
		if code, response := call(t, app, method, path, body); code != want {
			t.Fatalf("%s %s: got %d, want %d (%s)", method, path, code, want, response)
		}
	}
	assertStatus(http.MethodDelete, path+"?offline=true", "", fiber.StatusConflict)
	assertStatus(http.MethodPut, path, `{"enabled":false}`, fiber.StatusOK)
	assertStatus(http.MethodDelete, path, "", fiber.StatusConflict)
	assertStatus(http.MethodDelete, path+"?offline=true", "", fiber.StatusOK)

	if err := a.DB.First(&models.Destination{}, panel.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("destination lookup after removal: %v", err)
	}
	if err := a.DB.First(&models.AdsDestinationSync{}, panel.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("ads sync state lookup after removal: %v", err)
	}
}

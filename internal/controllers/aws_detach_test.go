package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/jobs"
	"microserver/internal/middleware"
	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
)

func TestAWSDetachAPI(t *testing.T) {
	a, app := subApp(t)
	a.Auth = &middleware.Auth{Secret: []byte("test key"), TTL: time.Minute}
	token, _, err := a.Auth.Issue(1, "admin")
	if err != nil {
		t.Fatal(err)
	}
	a.Engine = jobs.NewEngine(a.DB, 1)
	a.Orch = orchestrator.New(a.DB, a.Settings, nil, a.Engine)
	a.Orch.Register()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	p := app.Group("/servers", a.Auth.Required(func(id uint) bool { return id == 1 }))
	p.Post("/bulk", a.BulkServerAction)
	p.Post("/:id/aws-detach", a.DetachAWS)
	p.Delete("/:id", a.ServerAction(orchestrator.KindDelete))
	p.Get("/", a.ListServers)
	request := func(method, path, body string, status int, out any) {
		t.Helper()
		req := httptest.NewRequest(method, "/servers"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, res.StatusCode, status)
		}
		if out != nil {
			if err := json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}

	acc := models.ProviderAccount{Name: "Disabled AWS", Type: "aws_ec2"}
	if err := a.DB.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	var other models.Server
	if err := a.DB.Where("name = ?", "a").First(&other).Error; err != nil {
		t.Fatal(err)
	}
	aws := []models.Server{
		{Name: "offline", Status: models.ServerError, AWSIdentity: "test-ec2-offline", ProviderAccountID: acc.ID},
		{Name: "stopped", Status: models.ServerStopped, AWSIdentity: "test-ec2-stopped", ProviderAccountID: acc.ID},
	}
	if err := a.DB.Create(&aws).Error; err != nil {
		t.Fatal(err)
	}
	detachPath := fmt.Sprintf("/%d/aws-detach", aws[0].ID)
	if code, _ := call(t, app, "POST", "/servers"+detachPath, "{}"); code != fiber.StatusUnauthorized {
		t.Fatalf("unauthenticated detach: %d", code)
	}
	request("DELETE", fmt.Sprintf("/%d", aws[0].ID), "", fiber.StatusConflict, nil)
	request("POST", fmt.Sprintf("/%d/aws-detach", other.ID), "{}", fiber.StatusConflict, nil)
	request("POST", "/99999/aws-detach", "{}", fiber.StatusNotFound, nil)
	var single models.Job
	request("POST", detachPath, "{}", fiber.StatusAccepted, &single)
	var bulk []bulkResult
	request("POST", "/bulk", fmt.Sprintf(
		`{"ids":[%d,%d,99999,%d],"action":"aws-detach"}`, aws[1].ID, other.ID, aws[1].ID),
		fiber.StatusOK, &bulk)
	if len(bulk) != 3 || bulk[0].Job == nil || bulk[0].Job.Kind != orchestrator.KindAWSDetach ||
		bulk[1].Error == "" || bulk[2].Error != "server not found" {
		t.Fatalf("unexpected bulk results: %+v", bulk)
	}
	for _, id := range []uint{single.ID, bulk[0].Job.ID} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			var j models.Job
			if err := a.DB.First(&j, id).Error; err != nil {
				t.Fatal(err)
			}
			if j.Status == models.JobDone {
				break
			}
			if j.Status == models.JobFailed || time.Now().After(deadline) {
				t.Fatalf("detach job %d: %s (%s)", j.ID, j.Status, j.Error)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	var visible []models.Server
	request("GET", "/", "", fiber.StatusOK, &visible)
	if len(visible) != 2 {
		t.Fatalf("expected the two original servers, got %d", len(visible))
	}
	for _, s := range visible {
		if s.ProviderAccountID == acc.ID {
			t.Fatalf("detached server %d still listed", s.ID)
		}
	}
}

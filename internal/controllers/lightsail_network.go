package controllers

import (
	"context"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"
	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
)

func (a *App) LightsailNetworkProfile(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	if acc.Type != "aws_lightsail" {
		return errJSON(c, fiber.StatusBadRequest, "پروفایل شبکه برای حساب Lightsail در دسترس است")
	}
	profile := acc.LightsailNetworkProfile
	if profile.Ports == nil {
		profile.Ports = []models.LightsailPort{}
	}
	return c.JSON(profile)
}

func (a *App) SaveLightsailNetworkProfile(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	var in struct {
		Enabled *bool                  `json:"enabled"`
		Ports   []models.LightsailPort `json:"ports"`
	}
	if err := c.BodyParser(&in); err != nil || in.Enabled == nil {
		return errJSON(c, fiber.StatusBadRequest, "وضعیت اعمال خودکار پروفایل لازم است")
	}
	profile := models.LightsailNetworkProfile{Enabled: *in.Enabled}
	profile.Ports, err = orchestrator.NormalizeLightsailPorts(in.Ports)
	if err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	queued, err := a.Orch.SaveLightsailNetworkProfile(acc.ID, profile, source(c))
	if err != nil {
		return lightsailNetworkError(c, err)
	}
	return c.JSON(fiber.Map{"profile": profile, "jobs": queued})
}

func (a *App) LightsailNetwork(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if !s.IsLightsail() || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return lightsailNetworkError(c, orchestrator.ErrLightsailNetworkUnavailable)
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 12*time.Second)
	defer cancel()
	c.Set(fiber.HeaderCacheControl, "no-store")
	resp := fiber.Map{"profile_enabled": s.ProviderAccount.LightsailNetworkProfile.Enabled, "report": s.LightsailNetworkReport}
	var job models.Job
	err = a.DB.Where("server_id = ? AND kind = ?", s.ID, orchestrator.KindLightsailNetwork).Order("id DESC").First(&job).Error
	if err == nil {
		resp["job"] = &job
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	rules, err := a.Orch.LightsailFirewallRules(ctx, s)
	if err != nil {
		resp["rules_error"] = err.Error()
	} else {
		resp["rules"] = rules
	}
	return c.JSON(resp)
}

func (a *App) ApplyLightsailNetwork(c *fiber.Ctx) error {
	id, err := idParam(c)
	if err != nil {
		return err
	}
	job, err := a.Orch.QueueLightsailNetwork(id, source(c))
	if err != nil {
		return lightsailNetworkError(c, err)
	}
	return c.Status(fiber.StatusAccepted).JSON(job)
}

func lightsailNetworkError(c *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return errJSON(c, fiber.StatusNotFound, "حساب یا سرور پیدا نشد")
	case errors.Is(err, orchestrator.ErrLightsailNetworkDisabled), errors.Is(err, orchestrator.ErrAWSPurgePending),
		errors.Is(err, orchestrator.ErrLightsailNetworkUnavailable):
		return errJSON(c, fiber.StatusConflict, err.Error())
	default:
		return err
	}
}

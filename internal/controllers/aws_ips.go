package controllers

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/gofiber/fiber/v2"
	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/providers"
)

func (a *App) AWSIPs(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Second)
	defer cancel()
	inventory, err := a.Orch.ReadAWSIPs(ctx, s)
	switch {
	case err == nil:
		return c.JSON(inventory)
	case errors.Is(err, orchestrator.ErrAWSIPConflict), errors.Is(err, providers.ErrNotFound):
		return errJSON(c, fiber.StatusConflict, err.Error())
	default:
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
}

func (a *App) ReleaseAWSIP(c *fiber.Ctx) error {
	id, err := idParam(c)
	if err != nil {
		return err
	}
	var in struct {
		ID             string `json:"id"`
		Address        string `json:"address"`
		Name           string `json:"name"`
		Confirm        bool   `json:"confirm"`
		CheckOnly      bool   `json:"check_only"`
		AccountScoped  bool   `json:"account_scoped"`
		ConfirmAddress string `json:"confirm_address"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "درخواست آزادسازی نامعتبر است")
	}
	ip, ipErr := netip.ParseAddr(in.Address)
	if (!in.Confirm && !in.CheckOnly) || !arn.IsARN(in.ID) || len(in.ID) > 512 || ipErr != nil || !ip.Is4() {
		return errJSON(c, fiber.StatusBadRequest, "شناسه، IPv4 و تأیید آزادسازی لازم است")
	}
	var job *models.Job
	if in.AccountScoped {
		if !in.CheckOnly && in.ConfirmAddress != in.Address {
			return errJSON(c, fiber.StatusBadRequest, "برای تأیید، IPv4 دقیق را وارد کنید")
		}
		job, err = a.Orch.QueueAWSAccountIPRelease(id, in.ID, in.Address, in.Name, in.CheckOnly, source(c))
	} else {
		job, err = a.Orch.QueueAWSIPRelease(id, in.ID, in.Address, in.CheckOnly, source(c))
	}
	switch {
	case err == nil:
		return c.Status(fiber.StatusAccepted).JSON(job)
	case errors.Is(err, gorm.ErrRecordNotFound):
		return errJSON(c, fiber.StatusNotFound, "سرور پیدا نشد")
	case errors.Is(err, orchestrator.ErrAWSIPConflict):
		return errJSON(c, fiber.StatusConflict, err.Error())
	default:
		return err
	}
}

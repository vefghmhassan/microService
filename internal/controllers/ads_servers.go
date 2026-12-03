package controllers

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v2"
	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
)

type adsServerInput struct {
	Enabled   *bool  `json:"enabled"`
	ServerIDs []uint `json:"server_ids"`
	Revision  uint64 `json:"revision"`
}

type adsDestinationView struct {
	ID      uint                       `json:"id"`
	Name    string                     `json:"name"`
	Mode    string                     `json:"ads_mode"`
	Pending bool                       `json:"pending"`
	Sync    *models.AdsDestinationSync `json:"sync"`
}

func (a *App) GetAdsServers(c *fiber.Ctx) error {
	policy, err := orchestrator.LoadAdsPolicy(a.DB)
	if err != nil {
		return err
	}
	var dests []models.Destination
	if err := a.DB.Order("id").Find(&dests).Error; err != nil {
		return err
	}
	var states []models.AdsDestinationSync
	if err := a.DB.Find(&states).Error; err != nil {
		return err
	}
	byDest := make(map[uint]*models.AdsDestinationSync, len(states))
	for i := range states {
		byDest[states[i].DestinationID] = &states[i]
	}
	view := make([]adsDestinationView, 0)
	for _, d := range dests {
		state := byDest[d.ID]
		expected := policy.Enabled && d.Enabled && d.SupportsAds()
		if !expected && !(d.Enabled && d.SupportsAds()) && (state == nil || !state.Claimed) {
			continue
		}
		pending := expected && state == nil
		if state != nil {
			pending = state.Claimed != expected || (state.Claimed && state.PolicyRevision != policy.Revision)
		}
		view = append(view, adsDestinationView{ID: d.ID, Name: d.Name, Mode: d.Mode(), Pending: pending, Sync: state})
	}
	return c.JSON(fiber.Map{
		"enabled": policy.Enabled, "revision": policy.Revision, "server_ids": orchestrator.AdsServerIDs(policy),
		"destinations": view,
	})
}

func adsPolicyInput(c *fiber.Ctx, db *gorm.DB) (models.AdsServerPolicy, error) {
	var in adsServerInput
	if err := c.BodyParser(&in); err != nil || in.Enabled == nil || in.ServerIDs == nil {
		return models.AdsServerPolicy{}, fiber.ErrBadRequest
	}
	policy := orchestrator.WithAdsServerIDs(models.AdsServerPolicy{ID: 1, Enabled: *in.Enabled, Revision: in.Revision}, in.ServerIDs)
	if !policy.Enabled {
		return policy, nil
	}
	ids := orchestrator.AdsServerIDs(policy)
	if len(ids) == 0 {
		return policy, fiber.NewError(fiber.StatusBadRequest, "حداقل یک سرور را انتخاب کنید")
	}
	var count int64
	err := db.Model(&models.Server{}).
		Where("id IN ? AND role <> ? AND status NOT IN ?", ids, models.RoleMaster, []string{models.ServerDeleted, models.ServerDeleting}).
		Count(&count).Error
	if err != nil {
		return policy, err
	}
	if int64(len(ids)) != count {
		return policy, fiber.NewError(fiber.StatusBadRequest, "یک یا چند سرور انتخاب‌شده در دسترس نیست")
	}
	return policy, nil
}

func (a *App) PreviewAdsServers(c *fiber.Ctx) error {
	policy, err := adsPolicyInput(c, a.DB)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 45*time.Second)
	defer cancel()
	preview, err := a.Orch.PreviewAds(ctx, policy)
	if err != nil {
		return err
	}
	return c.JSON(preview)
}

func (a *App) SaveAdsServers(c *fiber.Ctx) error {
	var job *models.Job
	err := a.DB.Transaction(func(tx *gorm.DB) error {
		policy, err := adsPolicyInput(c, tx)
		if err != nil {
			return err
		}
		current, err := orchestrator.LoadAdsPolicy(tx)
		if err != nil {
			return err
		}
		if current.Revision != policy.Revision {
			return fiber.NewError(fiber.StatusConflict, "تنظیمات تغییر کرده است. صفحه را تازه کنید")
		}
		policy.Revision++
		if err := tx.Save(&policy).Error; err != nil {
			return err
		}
		job, err = a.Engine.CreateQueued(tx, orchestrator.KindAdsSync, nil, nil, source(c))
		return err
	})
	if err != nil {
		return err
	}
	a.Engine.Dispatch(job)
	return c.Status(fiber.StatusAccepted).JSON(job)
}

func (a *App) SyncAdsServers(c *fiber.Ctx) error {
	job, err := a.Engine.Enqueue(orchestrator.KindAdsSync, nil, nil, source(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON(job)
}

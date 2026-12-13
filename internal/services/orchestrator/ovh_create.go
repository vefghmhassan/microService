package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/providers"
)

// OVHcloud v1 provides no create idempotency key. Persist the unique name and
// project before submitting, then reconcile that name after an uncertain POST.
func (o *Orchestrator) createOVHInstance(ctx context.Context, r *jobs.Run, p *providers.OVH, s *models.Server, req providers.CreateRequest) (*providers.Instance, error) {
	if s.OVHCreateIntent != "" {
		return o.findOVHCreated(ctx, r, p, s)
	}
	base := firstNonEmpty(strings.TrimRight(truncate(sanitizeName(req.Name), 40), "-"), "server")
	req.Name = base + "-ms-" + randomSuffix(8)
	intent := p.CreateScope() + "/" + req.Name
	inst, err := p.CreateTracked(ctx, req, func() error {
		res := o.DB.Model(s).Where("ovh_create_intent = '' AND status NOT IN ?", []string{models.ServerDeleting, models.ServerDeleted}).Update("ovh_create_intent", intent)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("OVHcloud create cannot start: a request is pending or the server is being deleted")
		}
		s.OVHCreateIntent = intent
		r.Info("submitted OVHcloud instance name: %s", req.Name)
		return nil
	})
	if err == nil {
		return inst, o.recordOVHCreateRef(s, inst.Ref)
	}
	if s.OVHCreateIntent == "" {
		return nil, err
	}
	if errors.Is(err, providers.ErrOVHCreateUnknown) {
		r.Logf("warn", "%v; looking up the submitted instance", err)
		return o.findOVHCreated(ctx, r, p, s)
	}
	return nil, errors.Join(err, o.clearOVHCreateIntent(s))
}

func (o *Orchestrator) findOVHCreated(ctx context.Context, r *jobs.Run, p *providers.OVH, s *models.Server) (*providers.Instance, error) {
	scope, rest, ok := strings.Cut(s.OVHCreateIntent, "/")
	name, ref, _ := strings.Cut(rest, "/")
	if !ok || scope != p.CreateScope() {
		return nil, fmt.Errorf("%w: restore the original OVHcloud project and endpoint for %s", providers.ErrOVHCreateUnknown, name)
	}
	if ref != "" {
		return &providers.Instance{Ref: ref, Name: name, Region: s.Region}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		inst, err := p.FindCreated(ctx, s.Region, name)
		if err != nil {
			return nil, fmt.Errorf("%w for %s in %s: %w", providers.ErrOVHCreateUnknown, name, s.Region, err)
		}
		if inst != nil {
			if err := o.recordOVHCreateRef(s, inst.Ref); err != nil {
				return nil, err
			}
			r.Info("found OVHcloud instance %s (%s)", name, inst.Ref)
			return inst, nil
		}
		if err := sleep(ctx, 3*time.Second); err != nil {
			return nil, fmt.Errorf("%w: check %s in OVHcloud region %s before starting a new purchase: %w", providers.ErrOVHCreateUnknown, name, s.Region, err)
		}
	}
}

func (o *Orchestrator) recordOVHCreateRef(s *models.Server, ref string) error {
	intent := s.OVHCreateIntent + "/" + ref
	res := o.DB.Model(s).Where("ovh_create_intent = ?", s.OVHCreateIntent).Update("ovh_create_intent", intent)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errors.New("OVHcloud create record changed during recovery")
	}
	s.OVHCreateIntent = intent
	return nil
}

func (o *Orchestrator) clearOVHCreateIntent(s *models.Server) error {
	if err := o.DB.Model(s).Update("ovh_create_intent", "").Error; err != nil {
		return err
	}
	s.OVHCreateIntent = ""
	return nil
}

func (o *Orchestrator) saveOVHCreated(s *models.Server, inst *providers.Instance) error {
	res := o.DB.Model(s).Where("ovh_create_intent = ? AND status NOT IN ?", s.OVHCreateIntent, []string{models.ServerDeleting, models.ServerDeleted}).
		Updates(map[string]any{"provider_ref": inst.Ref, "ovh_create_intent": ""})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errors.New("OVHcloud server changed before its instance ID could be saved")
	}
	s.ProviderRef, s.OVHCreateIntent = inst.Ref, ""
	return nil
}

func (o *Orchestrator) rotateOVH(ctx context.Context, r *jobs.Run, p *providers.OVH, s *models.Server, req providers.CreateRequest) (*providers.RotateResult, error) {
	inst, err := o.createOVHInstance(ctx, r, p, s, req)
	if err != nil {
		return nil, err
	}
	ready, err := providers.WaitRunning(ctx, p, inst.Ref, 15*time.Minute)
	if err != nil {
		return nil, err
	}
	if s.Family() == models.FamilyV6 && ready.IPv6 == "" {
		// This replacement cannot serve the selected family. The old server
		// remains tracked until a usable replacement is available.
		if err := p.Delete(ctx, ready.Ref); err != nil && !errors.Is(err, providers.ErrNotFound) {
			return nil, fmt.Errorf("delete unusable OVHcloud replacement %s: %w", ready.Ref, err)
		}
		return nil, errors.Join(errors.New("OVHcloud replacement has no public IPv6 address"), o.clearOVHCreateIntent(s))
	}
	if err := p.Delete(ctx, s.ProviderRef); err != nil && !errors.Is(err, providers.ErrNotFound) {
		return nil, fmt.Errorf("OVHcloud replacement %s is ready but deleting %s failed: %w", ready.Ref, s.ProviderRef, err)
	}
	return &providers.RotateResult{Instance: ready, OldIP: s.IPv4, OldIPRef: s.IPRef, Recreated: true}, nil
}

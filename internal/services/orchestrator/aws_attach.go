package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/providers"
	"microserver/internal/services/sshx"
	"microserver/internal/services/xui"
)

var ErrAWSRegistered = errors.New("AWS instance is already registered")

type sudoRemote struct{ Remote }

func (r sudoRemote) Run(ctx context.Context, cmd string, logLine func(string)) (string, error) {
	return r.Remote.Run(ctx, "sudo -n -u root -- bash -c "+sshx.ShellQuote(cmd), logLine)
}

func (r sudoRemote) ReadFile(ctx context.Context, path string) (string, error) {
	return r.Run(ctx, "cat "+sshx.ShellQuote(path), nil)
}

func (o *Orchestrator) AttachAWS(ctx context.Context, s *models.Server, source string) (*models.Job, error) {
	if err := o.prepareAWSAttachment(ctx, s); err != nil {
		return nil, err
	}
	var job *models.Job
	err := o.DB.Transaction(func(tx *gorm.DB) error {
		var enabled int64
		if err := tx.Model(&models.ProviderAccount{}).Where("id = ? AND enabled = ? AND updated_at = ?", s.ProviderAccount.ID, true, s.ProviderAccount.UpdatedAt).Count(&enabled).Error; err != nil {
			return err
		}
		if enabled == 0 {
			return errors.New("AWS account changed during attachment; try again")
		}
		if err := tx.Omit("ProviderAccount").Create(s).Error; err != nil {
			return err
		}
		if s.Status != models.ServerStarting {
			return nil
		}
		var err error
		job, err = o.Engine.CreateQueued(tx, KindAWSPower, &s.ID, awsPowerParams{Action: "attach"}, source)
		return err
	})
	if err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) || strings.Contains(err.Error(), "servers.aws_identity") {
			return nil, ErrAWSRegistered
		}
		return nil, err
	}
	if job != nil {
		o.Engine.Dispatch(job)
	}
	return job, nil
}

func (o *Orchestrator) prepareAWSAttachment(ctx context.Context, s *models.Server) error {
	var acc models.ProviderAccount
	if err := o.DB.First(&acc, s.ProviderAccountID).Error; err != nil {
		return err
	}
	if !acc.Enabled || !providers.IsAWS(acc.Type) {
		return errors.New("an enabled AWS account is required")
	}
	life, err := o.awsClient(&acc)
	if err != nil {
		return err
	}
	inst, err := life.Inspect(ctx, s.ProviderRef)
	if err != nil {
		return err
	}
	if inst.Identity == "" || inst.Identity != s.AWSIdentity {
		return errors.New("AWS instance identity changed")
	}
	if inst.Issue != "" {
		return errors.New(inst.Issue)
	}
	if inst.Status != "running" && inst.Status != "stopped" {
		return fmt.Errorf("AWS instance is %s; wait until it is running or stopped", inst.Status)
	}
	var n int64
	if err := o.DB.Model(&models.Server{}).Where("aws_identity = ?", inst.Identity).Count(&n).Error; err != nil {
		return err
	}
	if n != 0 {
		return ErrAWSRegistered
	}
	s.ProviderAccount = &acc
	s.Region, s.IPv4, s.IPFamily = inst.Region, inst.IPv4, models.FamilyV4
	s.Status, s.SyncStatus, s.AWSSetup = models.ServerStopped, models.SyncPending, awsDiscoverPanel
	if s.Name == "" {
		s.Name = inst.Name
	}
	if ValidAWSDisplayName(s.Name) {
		s.AWSConfigNumbers = "{}"
	}
	s.Country = acc.Country
	var loc *models.Location
	if s.LocationID != 0 {
		loc = &models.Location{}
		if err := o.DB.Where("provider_account_id = ? AND region = ? AND enabled = ?", acc.ID, inst.Region, true).First(loc, s.LocationID).Error; err != nil {
			return errors.New("location must be enabled and belong to this AWS account and region")
		}
		s.Country = firstNonEmpty(loc.Country, acc.Country)
		if addon := o.locationAddon(loc); addon != nil {
			ApplyAddon(s, addon)
		} else {
			s.DNS = loc.DNS
		}
	}
	newIdentity(s, loc)
	if inst.Status == "running" {
		if err := pinAWSHost(ctx, life, s); err != nil {
			return err
		}
		s.Status = models.ServerStarting
	} else {
		s.IPv4 = ""
	}
	return nil
}

var ErrAWSHostFingerprint = errors.New("اثر انگشت SSH در AWS در دسترس نیست. اثر انگشت میزبان را از کنسول AWS بگیرید و در تنظیمات پیشرفته وارد کنید")

func pinAWSHost(ctx context.Context, life providers.AWSLifecycle, s *models.Server) error {
	if s.SSHHostKey != "" {
		return nil
	}
	if source, ok := life.(providers.AWSHostKeys); ok {
		lookup, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if pins, err := source.HostFingerprints(lookup, s.ProviderRef); err == nil && len(pins) > 0 {
			s.SSHHostKey = strings.Join(pins, ",")
			return nil
		}
	}
	return ErrAWSHostFingerprint
}

func (o *Orchestrator) awsClient(acc *models.ProviderAccount) (providers.AWSLifecycle, error) {
	if acc == nil || !providers.IsAWS(acc.Type) {
		return nil, providers.ErrAWSAttachOnly
	}
	p, err := o.Provider(acc)
	if err != nil {
		return nil, err
	}
	life, ok := p.(providers.AWSLifecycle)
	if !ok {
		return nil, errors.New("AWS lifecycle is unavailable")
	}
	return life, nil
}

func resetAWSStats(tx *gorm.DB, id uint, inbounds []xui.Inbound) error {
	if err := tx.Where("server_id = ?", id).Delete(&models.InboundStat{}).Error; err != nil {
		return err
	}
	if len(inbounds) == 0 {
		return nil
	}
	seen := map[int]bool{}
	for _, in := range inbounds {
		if seen[in.Port] {
			continue
		}
		seen[in.Port] = true
		row := models.InboundStat{ServerID: id, Port: in.Port, AWSInboundID: in.ID,
			RawUp: in.Up, RawDown: in.Down, Enabled: in.Enable, Protocol: in.Protocol,
			Remark: strings.TrimPrefix(in.Remark, ManagedPrefix), UpdatedAt: time.Now()}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

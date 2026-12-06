package orchestrator

import (
	"context"
	"errors"
	"strings"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/settings"
	"microserver/internal/services/xui"
)

type uploadParams struct {
	BaseName  string `json:"base_name,omitempty"`
	AWSPolicy bool   `json:"aws_policy,omitempty"`
}

func (o *Orchestrator) uploadAWSConfigs(ctx context.Context, s *models.Server, dest NamedDest, links []string, ordinals []int, base string, ads bool) error {
	client, ok := dest.Destination.(awsConfigDestination)
	if !ok {
		return errors.New("پنل مقصد از انتشار کانفیگ‌های نام‌گذاری‌شدهٔ AWS پشتیبانی نمی‌کند")
	}
	both, err := o.awsDestinationUsesBoth(dest)
	if err != nil {
		return err
	}
	entries, err := awsDestinationConfigs(s, links, ordinals, base, ads, both)
	if err != nil {
		return err
	}
	if s.UploadedIP != "" && s.UploadedIP != LinkHost(s) {
		if err := o.awsOwnsAddress(s, s.UploadedIP); err != nil {
			return err
		}
	}
	ids, err := client.ApplyAWSConfigs(ctx, destination.AWSConfigsRequest{Create: true, Ads: ads, Country: s.Country,
		CurrentAddress: LinkHost(s), PreviousAddress: s.UploadedIP, Configs: entries})
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if ids[entry.Key] == 0 {
			return errors.New("پنل مقصد انتشار همهٔ کانفیگ‌های AWS را تأیید نکرد")
		}
	}
	return nil
}

func (o *Orchestrator) awsFirstUploadPending(s *models.Server) (bool, error) {
	if !s.IsAWS() || !awsCanUsePanel(s) || s.Status != models.ServerActive || s.Role == models.RoleMaster || s.XUIPort == 0 ||
		s.UploadedAt != nil || s.PanelRemovedAt != nil || !o.Settings.Bool(settings.VPNPanelAuto) {
		return false, nil
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return false, err
	}
	return len(uploadIDs(snap.For(s))) > 0 && len(o.Dests()) > 0, nil
}

func (o *Orchestrator) queueAWSFirstUpload(r *jobs.Run, s *models.Server) {
	pending, err := o.awsFirstUploadPending(s)
	if err == nil && pending {
		_, err = o.Engine.Enqueue(KindUpload, &s.ID, uploadParams{AWSPolicy: true}, "auto")
	}
	if err != nil {
		r.Logf("warn", "vpn-pannel: %v", err)
	}
}

func (o *Orchestrator) awsPublishAll(ctx context.Context, r *jobs.Run) error {
	var servers []models.Server
	if err := o.DB.WithContext(ctx).Preload("ProviderAccount").
		Where("aws_identity <> '' AND status = ? AND xui_port > 0 AND role <> ?", models.ServerActive, models.RoleMaster).
		Find(&servers).Error; err != nil {
		return err
	}
	var errs []error
	queued := 0
	for i := range servers {
		s := &servers[i]
		pending, err := o.awsFirstUploadPending(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !pending {
			continue
		}
		if _, err := o.Engine.Enqueue(KindUpload, &s.ID, uploadParams{AWSPolicy: true}, r.Job.Source); err != nil {
			errs = append(errs, err)
			continue
		}
		queued++
	}
	r.Info("بررسی ارسال خودکار برای %d سرور AWS در صف قرار گرفت", queued)
	return errors.Join(errs...)
}

// Only live inbounds that match an opted-in template are eligible. Keep the
// template's publication format and routes, but use the live client settings.
func (o *Orchestrator) awsLiveUploadSnapshot(ctx context.Context, snap *Snapshot, s *models.Server) (*Snapshot, error) {
	remote, panel, err := o.RemoteFor(ctx, s)
	if err != nil {
		return nil, awsSSHError(err)
	}
	defer remote.Close()
	inbounds, err := panel.ListInbounds(ctx)
	if err != nil {
		return nil, errors.New("خواندن اینباندهای 3x-ui برای ارسال به vpn-pannel ناموفق بود")
	}
	return awsLiveUploadInbounds(snap, inbounds), nil
}

func awsLiveUploadInbounds(snap *Snapshot, inbounds []xui.Inbound) *Snapshot {
	byPort := make(map[int]xui.Inbound, len(inbounds))
	for _, in := range inbounds {
		if in.Enable && (in.NodeID == nil || *in.NodeID == 0) {
			byPort[in.Port] = in
		}
	}
	live := *snap
	live.Inbounds = nil
	for _, t := range snap.Inbounds {
		in, ok := byPort[t.Port]
		if !t.Enabled || !t.Upload || !ok || in.Protocol != t.Protocol || strings.TrimPrefix(in.Remark, ManagedPrefix) != t.Remark {
			continue
		}
		t.Settings, t.StreamSettings = string(in.Settings), string(in.StreamSettings)
		live.Inbounds = append(live.Inbounds, t)
	}
	return &live
}

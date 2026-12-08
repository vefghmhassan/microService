package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/destination"
)

type awsRenameParams struct {
	Name string `json:"name"`
}

type awsConfigDestination interface {
	ApplyAWSConfigs(context.Context, destination.AWSConfigsRequest) (map[string]uint, error)
}

var (
	ErrAWSRenameName        = errors.New("نام سرور باید بین ۱ تا ۸۰ نویسه باشد")
	ErrAWSRenameUnavailable = errors.New("تغییر نام برای این سرور AWS در دسترس نیست")
	ErrAWSRenamePending     = errors.New("تغییر نام این سرور در حال انجام است")
)

func (o *Orchestrator) QueueAWSRename(s *models.Server, name, source string) (*models.Job, error) {
	name = strings.TrimSpace(name)
	if !ValidAWSDisplayName(name) {
		return nil, ErrAWSRenameName
	}
	if !s.IsAWS() || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return nil, ErrAWSRenameUnavailable
	}
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	var pending models.Job
	err := o.DB.Where("server_id = ? AND kind = ? AND status IN ?", s.ID, KindAWSRename, []string{models.JobQueued, models.JobRunning}).First(&pending).Error
	if err == nil {
		var params awsRenameParams
		if json.Unmarshal([]byte(pending.Params), &params) == nil && name == params.Name {
			return &pending, nil
		}
		return nil, ErrAWSRenamePending
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	return o.Engine.Enqueue(KindAWSRename, &s.ID, awsRenameParams{Name: name}, source)
}

func (o *Orchestrator) awsRename(ctx context.Context, r *jobs.Run) error {
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	var params awsRenameParams
	if err := r.Params(&params); err != nil {
		return err
	}
	if !ValidAWSDisplayName(params.Name) {
		return ErrAWSRenameName
	}
	o.awsRenameMu.Lock()
	defer o.awsRenameMu.Unlock()
	o.adsRun.Lock()
	defer o.adsRun.Unlock()
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if !s.IsAWS() {
		return ErrAWSRenameUnavailable
	}
	if err := o.checkAWSDisplayName(s, params.Name); err != nil {
		return err
	}

	changes, err := o.prepareAWSRename(ctx, r, s, params.Name)
	if err != nil {
		return err
	}
	return applyAWSRename(ctx, r, changes)
}

func (o *Orchestrator) checkAWSDisplayName(s *models.Server, name string) error {
	var names []string
	if err := o.DB.Model(&models.Server{}).Where("id <> ? AND status <> ? AND (aws_identity <> '' OR aws_setup <> '')", s.ID, models.ServerDeleted).Pluck("name", &names).Error; err != nil {
		return err
	}
	for _, other := range names {
		if strings.EqualFold(name, other) {
			return fmt.Errorf("نام «%s» در اختیار یک سرور AWS دیگر است", name)
		}
	}
	return nil
}

type awsRenameChange struct {
	name    string
	client  awsConfigDestination
	request destination.AWSConfigsRequest
	matched map[string]uint
}

func (o *Orchestrator) prepareAWSRename(ctx context.Context, r *jobs.Run, s *models.Server, name string) ([]awsRenameChange, error) {
	var visible, links []string
	var targets []NamedDest
	var err error
	if s.UploadedAt != nil && s.PanelRemovedAt == nil && !o.NodeOnly() {
		targets, err = o.awsRenameTargets(s)
		if err != nil {
			return nil, err
		}
	}
	if len(targets) != 0 && !awsCanUsePanel(s) {
		return nil, errors.New("برای بررسی کانفیگ‌های منتشرشده، ابتدا پنل سرور AWS را در دسترس قرار دهید")
	}
	if awsCanUsePanel(s) && s.XUIPort != 0 {
		r.Step("خواندن نام و مشخصات کانفیگ‌های AWS")
		readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		configs, err := o.awsRawConfigSet(readCtx, s)
		if err != nil {
			return nil, err
		}
		visible = configs.urls()
		if len(targets) != 0 {
			links, err = o.awsRenameLinks(readCtx, s, visible)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(targets) != 0 && len(links) == 0 {
		return nil, errors.New("کانفیگ منتشرشدهٔ این سرور برای تطبیق در دسترس نیست")
	}

	unlock := o.awsConfigNumberLock(s.ID)
	defer unlock()
	var current models.Server
	if err := o.DB.Select("aws_config_numbers").First(&current, s.ID).Error; err != nil {
		return nil, err
	}
	numbers, err := readAWSConfigNumbers(current.AWSConfigNumbers)
	if err != nil {
		return nil, err
	}
	vs, err := awsConfigSlots(s, visible)
	if err != nil {
		return nil, err
	}
	ls, err := awsConfigSlots(s, links)
	if err != nil {
		return nil, err
	}
	addAWSConfigNumbers(numbers, append(vs, ls...))
	if len(targets) != 0 {
		r.Step("پیش‌بررسی نام‌ها در پنل مقصد")
	}
	changes, err := o.previewAWSRename(ctx, r, s, targets, links, awsNumbers(ls, numbers), name)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(numbers)
	if err != nil {
		return nil, err
	}
	s.Name, s.AWSConfigNumbers = name, string(raw)
	if err := o.DB.Model(s).Select("name", "aws_config_numbers").Updates(s).Error; err != nil {
		return nil, err
	}
	r.PublishServer(s)
	return changes, nil
}

func (o *Orchestrator) awsRenameLinks(ctx context.Context, s *models.Server, visible []string) ([]string, error) {
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return nil, err
	}
	us := o.forUpload(snap, s)
	if working := splitIDs(s.UploadedInbounds); len(working) != 0 {
		us.Inbounds = slices.DeleteFunc(slices.Clone(us.Inbounds), func(t models.InboundTemplate) bool { return !working[t.ID] })
	}
	if len(uploadIDs(us)) == 0 {
		// A previously uploaded live client can still match after its inbound
		// is removed from the publication configuration.
		return visible, nil
	}
	links, _, err := o.buildUploadEntries(ctx, us, s)
	if err != nil && len(links) == 0 {
		return nil, err
	}
	return links, nil
}

func (o *Orchestrator) awsRenameTargets(s *models.Server) ([]NamedDest, error) {
	if s.AdsOnly {
		return o.adsOnlyRenameTargets(s)
	}
	published, err := awsPublished(s)
	if err != nil {
		return nil, err
	}
	if len(published) == 0 {
		return o.Dests(), nil
	}
	targets, err := o.awsDestinations(s)
	if err != nil {
		return nil, err
	}
	if len(targets) != len(published) {
		return nil, errors.New("حداقل یکی از پنل‌های مقصد این سرور در دسترس نیست")
	}
	return targets, nil
}

func (o *Orchestrator) previewAWSRename(ctx context.Context, r *jobs.Run, s *models.Server, targets []NamedDest, links []string, ordinals []int, name string) ([]awsRenameChange, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	for _, address := range []string{s.UploadedIP, LinkHost(s), s.CDNHostname} {
		if err := o.awsOwnsAddress(s, address); err != nil {
			return nil, err
		}
	}
	published, err := awsPublished(s)
	if err != nil {
		return nil, err
	}
	var out []awsRenameChange
	for _, target := range targets {
		client, ok := target.Destination.(awsConfigDestination)
		if !ok {
			return nil, fmt.Errorf("%s: پنل مقصد از تغییر نام AWS پشتیبانی نمی‌کند", target.Name)
		}
		// Normal configs may still exist when the publication history only
		// contains Ads, so inspect the normal mode on every destination.
		modes := []bool{false}
		if s.AdsOnly {
			modes = []bool{true}
		} else if slices.Contains(target.Ads, true) {
			modes = append(modes, true)
		}
		both, err := o.awsDestinationUsesBoth(target)
		if err != nil {
			return nil, err
		}
		for _, ads := range modes {
			entries, err := awsDestinationConfigs(s, links, ordinals, name, ads, both)
			if err != nil {
				return nil, err
			}
			request := destination.AWSConfigsRequest{Preview: true, Ads: ads, CurrentAddress: LinkHost(s), PreviousAddress: s.UploadedIP,
				RequireMatch: true, AllowMissingMode: ads || !slices.Contains(published[target.ID], ads), Configs: entries}
			matched, err := client.ApplyAWSConfigs(ctx, request)
			if err != nil {
				return nil, fmt.Errorf("سرور %q (#%d)، مقصد %q: %w", s.Name, s.ID, target.Name, err)
			}
			if len(matched) == 0 {
				if ads {
					r.Info("%s: برای این سرور رکورد Ads پیدا نشد", target.Name)
				}
				continue
			}
			request.Preview = false
			request.AllowMissingMode = false
			request.ExpectedIDs = matched
			out = append(out, awsRenameChange{name: target.Name, client: client, request: request, matched: matched})
		}
	}
	if len(out) == 0 && len(published) == 0 && !s.AdsOnly {
		return nil, errors.New("کانفیگ قدیمی این سرور در مقصدهای فعلی پیدا نشد")
	}
	return out, nil
}

func (o *Orchestrator) awsDestinationUsesBoth(target NamedDest) (bool, error) {
	if len(target.Ads) > 1 {
		return true, nil
	}
	var configured models.Destination
	err := o.DB.Select("ads", "ads_mode").First(&configured, target.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil && configured.Mode() == models.AdsBoth, err
}

func applyAWSRename(ctx context.Context, r *jobs.Run, changes []awsRenameChange) error {
	if len(changes) == 0 {
		return nil
	}
	r.Step("تغییر نام رکوردهای موجود در پنل مقصد")
	var errs []error
	for _, change := range changes {
		result, err := change.client.ApplyAWSConfigs(ctx, change.request)
		if err == nil && !maps.Equal(result, change.matched) {
			err = errors.New("رکوردهای مقصد پس از پیش‌بررسی تغییر کردند")
		}
		if err != nil {
			problem := fmt.Errorf("%s: %w", change.name, err)
			r.Logf("warn", "%v", problem)
			errs = append(errs, problem)
			continue
		}
		r.Info("%s: نام %d رکورد مقصد تأیید شد", change.name, len(result))
	}
	return errors.Join(errs...)
}

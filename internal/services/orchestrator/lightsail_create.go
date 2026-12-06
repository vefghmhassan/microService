package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/providers"
	"microserver/internal/services/sshx"
)

const (
	lightsailCreate  = "lightsail_create"
	lightsailWait    = "lightsail_wait"
	lightsailSSHUser = "microserver"
)

type lightsailLaunch struct {
	Zone  string
	Token string
}

var (
	ErrLightsailSelection = errors.New("انتخاب سرور Lightsail نامعتبر است")
	ErrLightsailNameInUse = errors.New("این نام قبلاً برای این حساب و ریجن Lightsail ثبت شده است")
	lightsailName         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,98}[A-Za-z0-9]$`)
)

func (o *Orchestrator) QueueLightsailProvision(ctx context.Context, acc *models.ProviderAccount, p ProvisionParams, count int, source string) ([]*models.Job, error) {
	if acc.Type != "aws_lightsail" || !acc.Enabled {
		return nil, ErrLightsailNetworkUnavailable
	}
	if count < 1 || count > 10 || p.IPFamily == models.FamilyV6 || p.Role != "" || p.Region == "" || p.Zone == "" || p.Image == "" || p.Plan == "" {
		return nil, fmt.Errorf("%w: ریجن، زون، سیستم‌عامل و پلن IPv4 را انتخاب کنید", ErrLightsailSelection)
	}
	if o.Key == nil || o.Key.PublicKey == "" {
		return nil, errors.New("کلید SSH سرویس آماده نیست")
	}
	p.Name = strings.TrimSpace(p.Name)
	names := make([]string, count)
	for i := range names {
		name := p.Name
		if name == "" {
			name = "ms-" + p.Region + "-" + randomSuffix(6)
		} else if count > 1 {
			name += "-" + string(rune('a'+i))
		}
		if !lightsailName.MatchString(name) {
			return nil, fmt.Errorf("%w: نام باید ۲ تا ۱۰۰ نویسهٔ انگلیسی داشته باشد و با حرف یا عدد شروع و تمام شود", ErrLightsailSelection)
		}
		names[i] = name
	}
	prov, err := o.Provider(acc)
	if err != nil {
		return nil, err
	}
	launch, ok := prov.(providers.LightsailProvisioner)
	if !ok {
		return nil, ErrLightsailNetworkUnavailable
	}
	regions, err := prov.Regions(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(regions, func(region providers.Option) bool {
		return region.ID == p.Region && slices.Contains(region.Zones, p.Zone)
	}) {
		return nil, fmt.Errorf("%w: زون در این ریجن در دسترس نیست", ErrLightsailSelection)
	}
	catalog, err := launch.LightsailCatalog(ctx, p.Region)
	if err != nil {
		return nil, err
	}
	image := slices.IndexFunc(catalog.Images, func(image providers.LightsailImage) bool { return image.ID == p.Image })
	plan := slices.IndexFunc(catalog.Plans, func(plan providers.LightsailPlan) bool { return plan.ID == p.Plan })
	if image < 0 || plan < 0 || catalog.Plans[plan].Power < catalog.Images[image].MinPower {
		return nil, fmt.Errorf("%w: سیستم‌عامل یا پلن در این ریجن در دسترس نیست یا با هم سازگار نیستند", ErrLightsailSelection)
	}

	queued := make([]*models.Job, 0, count)
	o.awsQueueMu.Lock()
	err = o.DB.Transaction(func(tx *gorm.DB) error {
		var current models.ProviderAccount
		if err := tx.First(&current, acc.ID).Error; err != nil {
			return err
		}
		if !current.Enabled || !current.UpdatedAt.Equal(acc.UpdatedAt) {
			return ErrLightsailNetworkUnavailable
		}
		for _, name := range names {
			ref := p.Region + "/" + name
			var existing int64
			if err := tx.Model(&models.Server{}).Where("provider_account_id = ? AND provider_ref = ? AND status <> ?", acc.ID, ref, models.ServerDeleted).Count(&existing).Error; err != nil {
				return err
			}
			if existing != 0 {
				return ErrLightsailNameInUse
			}
			s := models.Server{
				Name: name, ProviderAccountID: acc.ID, ProviderRef: ref, Region: p.Region, Plan: p.Plan, Image: p.Image,
				Country: strings.ToUpper(firstNonEmpty(p.Country, acc.Country)), Status: models.ServerStarting, SyncStatus: models.SyncPending,
				AWSSetup: awsInstallPanel, IPFamily: models.FamilyV4, SSHUser: lightsailSSHUser,
			}
			if ValidAWSDisplayName(s.Name) {
				s.AWSConfigNumbers = "{}"
			}
			newIdentity(&s, nil)
			if err := tx.Create(&s).Error; err != nil {
				return err
			}
			job, err := o.Engine.CreateQueued(tx, KindAWSPower, &s.ID, awsPowerParams{Action: "attach"}, source)
			if err != nil {
				return err
			}
			op := awsOperation{JobID: job.ID, Action: "attach", Phase: lightsailCreate,
				Provision: &lightsailLaunch{Zone: p.Zone, Token: randomSuffix(16)}}
			if err := o.checkpointAWS(tx, &s, &op); err != nil {
				return err
			}
			queued = append(queued, job)
		}
		return nil
	})
	o.awsQueueMu.Unlock()
	if err != nil {
		return nil, err
	}
	for _, job := range queued {
		o.Engine.Dispatch(job)
	}
	return queued, nil
}

func (o *Orchestrator) lightsailProvisioner(acc *models.ProviderAccount) (providers.LightsailProvisioner, error) {
	if acc == nil || acc.Type != "aws_lightsail" {
		return nil, ErrLightsailNetworkUnavailable
	}
	p, err := o.Provider(acc)
	if err != nil {
		return nil, err
	}
	launch, ok := p.(providers.LightsailProvisioner)
	if !ok {
		return nil, ErrLightsailNetworkUnavailable
	}
	return launch, nil
}

func (o *Orchestrator) launchLightsail(ctx context.Context, r *jobs.Run, s *models.Server, op *awsOperation) error {
	if op.Provision == nil || op.Provision.Token == "" {
		return errors.New("Lightsail creation details are missing")
	}
	launch, err := o.lightsailProvisioner(s.ProviderAccount)
	if err != nil {
		return err
	}
	if op.Phase == lightsailCreate {
		r.Step("create Lightsail instance")
		// The AWS name and request tag let a resumed job recover after losing the create response.
		_, err := launch.OwnedLightsail(ctx, s.ProviderRef, op.Provision.Token)
		if errors.Is(err, providers.ErrNotFound) {
			createCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			err = launch.CreateLightsail(createCtx, providers.LightsailCreateRequest{
				Ref: s.ProviderRef, Zone: op.Provision.Zone, Image: s.Image, Plan: s.Plan,
				UserData: lightsailSSHUserData(o.Key.PublicKey), Token: op.Provision.Token,
			})
			cancel()
		}
		if err != nil {
			return fmt.Errorf("create Lightsail instance %s: %w", s.ProviderRef, err)
		}
		op.Phase = lightsailWait
		if err := o.checkpointAWS(o.DB, s, op); err != nil {
			return err
		}
	}

	r.Step("wait for Lightsail public IPv4")
	wait, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	for {
		inst, err := launch.OwnedLightsail(wait, s.ProviderRef, op.Provision.Token)
		if err == nil && inst.Running() && net.ParseIP(inst.IPv4).To4() != nil {
			s.AWSIdentity, s.IPv4 = inst.Identity, inst.IPv4
			op.Phase = "bootstrap"
			return o.checkpointAWS(o.DB, s, op, "aws_identity", "ipv4")
		}
		if err != nil && !errors.Is(err, providers.ErrNotFound) {
			return err
		}
		if err := sleep(wait, 5*time.Second); err != nil {
			return fmt.Errorf("wait for Lightsail instance %s: %w", s.ProviderRef, err)
		}
	}
}

func pinNewLightsailHost(ctx context.Context, life providers.AWSLifecycle, s *models.Server) error {
	wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		err := pinAWSHost(wait, life, s)
		if err == nil {
			return nil
		}
		if sleep(wait, 5*time.Second) != nil {
			return err
		}
	}
}

func lightsailSSHUserData(publicKey string) string {
	return fmt.Sprintf(`#!/bin/bash
set -eu
user=%s
home=/home/$user
id "$user" >/dev/null 2>&1 || useradd -m -d "$home" -s /bin/bash "$user"
install -d -m 700 -o "$user" -g "$(id -gn "$user")" "$home/.ssh"
install -m 600 -o "$user" -g "$(id -gn "$user")" /dev/null "$home/.ssh/authorized_keys"
printf '%%s\n' %s > "$home/.ssh/authorized_keys"
if command -v restorecon >/dev/null; then restorecon -R "$home/.ssh"; fi
printf '%%s ALL=(ALL) NOPASSWD: ALL\n' "$user" > /etc/sudoers.d/90-microserver
chmod 0440 /etc/sudoers.d/90-microserver
`, sshx.ShellQuote(lightsailSSHUser), sshx.ShellQuote(strings.TrimSpace(publicKey)))
}

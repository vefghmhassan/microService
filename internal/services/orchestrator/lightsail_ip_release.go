package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/providers"
)

type awsIPReleaseParams struct {
	ARN           string `json:"arn"`
	Address       string `json:"address"`
	Name          string `json:"name,omitempty"`
	Ref           string `json:"ref"`
	Identity      string `json:"identity"`
	AccountID     uint   `json:"account_id"`
	CheckOnly     bool   `json:"check_only,omitempty"`
	AccountScoped bool   `json:"account_scoped,omitempty"`
}

var lightsailStaticIPName = regexp.MustCompile(`^\w[\w-]{0,253}\w$`)

func (o *Orchestrator) lightsailReleaseConflict(s *models.Server, jobID uint, accountScoped bool) error {
	if !accountScoped && s.AWSSetup != "" {
		return awsIPConflict("راه‌اندازی نمونهٔ Lightsail در جریان است")
	}
	if !accountScoped && s.AWSOperation != "" {
		var op awsOperation
		if err := json.Unmarshal([]byte(s.AWSOperation), &op); err != nil || op.Phase != "complete" {
			return awsIPConflict("یک عملیات AWS برای این سرور نیاز به تکمیل دارد")
		}
	}
	purge, err := o.pendingAWSPurge(s.ProviderAccountID)
	if err != nil {
		return err
	}
	if purge != nil {
		return awsIPConflict("حذف حساب AWS در جریان است")
	}
	var count int64
	if err := o.DB.Model(&models.Job{}).Where("server_id = ? AND id <> ? AND kind IN ? AND status IN ?",
		s.ID, jobID, []string{KindAWSPower, KindAWSDetach, KindAWSReleaseIP},
		[]string{models.JobQueued, models.JobRunning}).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return awsIPConflict("عملیات دیگری برای این سرور در صف یا در حال اجراست")
	}
	return nil
}

func (o *Orchestrator) releaseIPLink(s *models.Server, owner arn.ARN, instanceName, id, address string) (models.LightsailIPLink, error) {
	var link models.LightsailIPLink
	if !lightsailIPMatchesOwner(owner, id) || !validIPv4(address) {
		return link, awsIPConflict("هویت IP با حساب یا Region سرور مطابقت ندارد")
	}
	err := o.DB.First(&link, "arn = ?", id).Error
	if err == nil {
		if link.InstanceARN == s.AWSIdentity && link.Address == address && link.Name != "" {
			return link, nil
		}
		return link, awsIPConflict("سابقهٔ معتبر برای این IP و این نمونه وجود ندارد")
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return link, err
	}
	names := []string{s.LightsailStaticIPName}
	var op awsOperation
	if json.Unmarshal([]byte(s.AWSOperation), &op) == nil && op.Lightsail != nil {
		rot := op.Lightsail
		names = append(names, rot.Original.Name, rot.Candidate.Name, rot.ManagedBefore.Name)
	}
	for _, name := range names {
		ip := providers.LightsailStaticIP{ARN: id, Address: address, Name: name}
		if name != "" && legacyLightsailIP(s, instanceName, ip) {
			return models.LightsailIPLink{ARN: id, InstanceARN: s.AWSIdentity, Name: name, Address: address}, nil
		}
	}
	return link, awsIPConflict("سابقهٔ معتبر برای این IP و این نمونه وجود ندارد")
}

func (o *Orchestrator) QueueAWSIPRelease(id uint, ipARN, address string, checkOnly bool, source string) (*models.Job, error) {
	return o.queueAWSIPRelease(id, awsIPReleaseParams{ARN: ipARN, Address: address, CheckOnly: checkOnly}, source)
}

func (o *Orchestrator) QueueAWSAccountIPRelease(id uint, ipARN, address, name string, checkOnly bool, source string) (*models.Job, error) {
	return o.queueAWSIPRelease(id, awsIPReleaseParams{
		ARN: ipARN, Address: address, Name: name, CheckOnly: checkOnly, AccountScoped: true,
	}, source)
}

func (o *Orchestrator) queueAWSIPRelease(id uint, p awsIPReleaseParams, source string) (*models.Job, error) {
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return nil, err
	}
	owner, instanceName, err := awsIPServer(&s)
	if err != nil {
		return nil, err
	}
	if owner.Service != "lightsail" {
		return nil, awsIPConflict("آزادسازی از پنل فقط برای Static IP سرویس Lightsail فراهم است")
	}
	link, err := o.releaseTarget(&s, owner, instanceName, p)
	if err != nil {
		return nil, err
	}
	if p.CheckOnly && !link.ReleaseRequested {
		return nil, awsIPConflict("درخواست آزادسازی برای بررسی وجود ندارد")
	}
	if err := o.lightsailReleaseConflict(&s, 0, p.AccountScoped); err != nil {
		return nil, err
	}
	p.Ref, p.Identity, p.AccountID = s.ProviderRef, s.AWSIdentity, s.ProviderAccountID
	return o.Engine.Enqueue(KindAWSReleaseIP, &id, p, source)
}

func (o *Orchestrator) releaseTarget(s *models.Server, owner arn.ARN, instanceName string, p awsIPReleaseParams) (models.LightsailIPLink, error) {
	if !p.AccountScoped {
		return o.releaseIPLink(s, owner, instanceName, p.ARN, p.Address)
	}
	var link models.LightsailIPLink
	if !lightsailIPMatchesOwner(owner, p.ARN) || !validIPv4(p.Address) || !lightsailStaticIPName.MatchString(p.Name) {
		return link, awsIPConflict("هویت IP با حساب یا Region سرور مطابقت ندارد")
	}
	err := o.DB.First(&link, "arn = ?", p.ARN).Error
	switch {
	case err == nil:
		if link.Address != p.Address || link.Name != p.Name || link.InstanceARN != "" {
			return link, awsIPConflict("هویت آدرس تغییر کرده یا سابقهٔ سرور برای آن ثبت شده است")
		}
		if link.ReleaseRequested {
			return link, nil
		}
	case errors.Is(err, gorm.ErrRecordNotFound):
		link = models.LightsailIPLink{ARN: p.ARN, Name: p.Name, Address: p.Address}
	default:
		return link, err
	}
	ip := providers.LightsailStaticIP{ARN: p.ARN, Name: p.Name, Address: p.Address}
	return link, o.accountStaticIPConflict(owner, ip)
}

// An account release must also honor older records and reserved candidates
// of other instances using this AWS account, including via another panel account.
func (o *Orchestrator) accountStaticIPConflict(owner arn.ARN, ip providers.LightsailStaticIP) error {
	prefix := arn.ARN{Partition: owner.Partition, Service: owner.Service, Region: owner.Region, AccountID: owner.AccountID, Resource: "Instance/"}
	var registered []models.Server
	if err := o.DB.Select("provider_ref", "aws_operation", "lightsail_static_ip_arn", "lightsail_static_ip_name").
		Where("aws_identity LIKE ?", prefix.String()+"%").Find(&registered).Error; err != nil {
		return err
	}
	for _, s := range registered {
		_, instance, _ := strings.Cut(s.ProviderRef, "/")
		if legacyLightsailIP(&s, instance, ip) {
			return awsIPConflict("این IP به سابقهٔ یک سرور ثبت‌شده تعلق دارد")
		}
		var op awsOperation
		if json.Unmarshal([]byte(s.AWSOperation), &op) != nil || op.Phase == "complete" || op.Lightsail == nil {
			continue
		}
		rot := op.Lightsail
		for _, reserved := range []providers.LightsailStaticIP{rot.Original, rot.Candidate, rot.ManagedBefore} {
			if reserved.Name == ip.Name || reserved.ARN == ip.ARN {
				return awsIPConflict("این IP در یک عملیات تعویض Lightsail رزرو شده است")
			}
		}
	}
	return nil
}

func (o *Orchestrator) awsReleaseIP(ctx context.Context, r *jobs.Run) error {
	var p awsIPReleaseParams
	if err := r.Params(&p); err != nil {
		return err
	}
	if r.Job.ServerID == nil {
		return errors.New("missing Lightsail server for Static IP release")
	}
	ctx, cancel := context.WithTimeout(ctx, lightsailIPRequestWindow)
	defer cancel()
	defer o.awsLock(*r.Job.ServerID)()
	var s models.Server
	if err := o.DB.WithContext(ctx).Preload("ProviderAccount").First(&s, *r.Job.ServerID).Error; err != nil {
		return err
	}
	owner, instanceName, err := awsIPServer(&s)
	if err != nil {
		return err
	}
	if owner.Service != "lightsail" || p.Ref != s.ProviderRef || p.Identity != s.AWSIdentity || p.AccountID != s.ProviderAccountID {
		return awsIPConflict("حساب، Region یا نمونه پس از تأیید تغییر کرده است")
	}
	unlock, err := o.lockLightsailAccount(ctx, owner.Partition+":"+owner.AccountID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := o.lightsailReleaseConflict(&s, r.Job.ID, p.AccountScoped); err != nil {
		return err
	}
	link, err := o.releaseTarget(&s, owner, instanceName, p)
	if err != nil {
		return err
	}
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return err
	}
	api, ok := life.(providers.LightsailStaticIPs)
	if !ok {
		return errors.New("Lightsail Static IP management is unavailable")
	}
	r.Step(fmt.Sprintf("بررسی %s در حساب %s، Region %s", p.Address, owner.AccountID, owner.Region))
	instance, err := inspectAWSIPServer(ctx, life, &s, owner)
	if err != nil {
		return err
	}
	if link.ReleaseRequested {
		return o.confirmLightsailRelease(ctx, r, api, &s, link, len(link.OperationIDs) != 0)
	}
	if p.CheckOnly {
		return awsIPConflict("درخواست آزادسازی برای بررسی وجود ندارد")
	}

	r.Step("بررسی اتصال IP و انتشارهای ثبت‌شده")
	if err := o.publicationMu.LockContext(ctx); err != nil {
		return err
	}
	ids, sent, err := o.sendLightsailRelease(ctx, api, &s, owner, link, r.Job.ID, instance.IPv4)
	o.publicationMu.Unlock()
	if !sent {
		return err
	}
	link.OperationIDs = ids
	if err != nil {
		r.Logf("warn", "AWS did not confirm the release request: %s", err)
		if checkErr := o.confirmLightsailRelease(ctx, r, api, &s, link, false); checkErr != nil {
			return errors.Join(err, checkErr)
		}
		return nil
	}
	return o.confirmLightsailRelease(ctx, r, api, &s, link, true)
}

func (o *Orchestrator) sendLightsailRelease(ctx context.Context, api providers.LightsailStaticIPs, s *models.Server, owner arn.ARN, link models.LightsailIPLink, jobID uint, liveIPv4 string) ([]string, bool, error) {
	ip, err := api.GetStaticIP(ctx, s.ProviderRef, s.AWSIdentity, link.Name)
	if err != nil {
		return nil, false, err
	}
	if ip.ARN != link.ARN || ip.Address != link.Address || ip.Name != link.Name {
		return nil, false, awsIPConflict("هویت یا آدرس Static IP در AWS تغییر کرده است")
	}
	if ip.AttachedTo != "" || ip.Address == liveIPv4 {
		return nil, false, awsIPConflict("این Static IP به یک نمونه متصل است")
	}
	inUse, err := o.lightsailIPInUse(ctx, ip.Address)
	if err != nil {
		return nil, false, err
	}
	if inUse {
		return nil, false, awsIPConflict("این آدرس هنوز در پنل یا انتشارهای ثبت‌شده استفاده می‌شود")
	}
	if err := o.lightsailReleaseConflict(s, jobID, link.InstanceARN == ""); err != nil {
		return nil, false, err
	}
	if link.InstanceARN == "" {
		if err := o.accountStaticIPConflict(owner, ip); err != nil {
			return nil, false, err
		}
	}

	// Commit before the call. A resumed job reconciles this ARN even if the
	// process stopped before AWS returned operation IDs.
	if err := o.DB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&link).Error; err != nil {
		return nil, false, err
	}
	record := o.DB.Model(&models.LightsailIPLink{}).
		Where("arn = ? AND instance_arn = ? AND name = ? AND address = ?", link.ARN, link.InstanceARN, link.Name, link.Address)
	intent := record.WithContext(ctx).Where("release_requested = ?", false).Update("release_requested", true)
	if intent.Error != nil {
		return nil, false, intent.Error
	}
	if intent.RowsAffected != 1 {
		return nil, false, awsIPConflict("برای این IP درخواست آزادسازی ثبت شده است")
	}

	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ids, err := api.ChangeStaticIP(requestCtx, s.ProviderRef, s.AWSIdentity, providers.LightsailReleaseIP, ip)
	cancel()
	if errors.Is(err, providers.ErrLightsailIPRejected) {
		saveErr := record.Update("release_requested", false).Error
		return nil, false, errors.Join(err, saveErr)
	}
	if len(ids) != 0 {
		saveErr := record.Select("operation_ids").Updates(&models.LightsailIPLink{OperationIDs: ids}).Error
		err = errors.Join(err, saveErr)
	}
	return ids, true, err
}

func (o *Orchestrator) confirmLightsailRelease(ctx context.Context, r *jobs.Run, api providers.LightsailStaticIPs, s *models.Server, link models.LightsailIPLink, poll bool) error {
	r.Step("بررسی نتیجهٔ آزادسازی در Lightsail")
	var operationFailure error
	for {
		operationsDone := true
		for _, id := range link.OperationIDs {
			done, err := api.StaticIPOperation(ctx, s.ProviderRef, s.AWSIdentity, id)
			switch {
			case errors.Is(err, providers.ErrLightsailIPRejected):
				operationFailure = errors.Join(operationFailure, err)
			case errors.Is(err, providers.ErrNotFound):
				// AWS can expire the operation record. Verify the resource.
			case err != nil:
				return fmt.Errorf("بررسی عملیات آزادسازی در AWS انجام نشد: %w", err)
			default:
				operationsDone = operationsDone && done
			}
		}
		ip, err := api.GetStaticIP(ctx, s.ProviderRef, s.AWSIdentity, link.Name)
		if errors.Is(err, providers.ErrNotFound) && operationsDone && operationFailure == nil {
			r.Info("AWS تأیید کرد که آدرس %s دیگر در موجودی Lightsail وجود ندارد", link.Address)
			return nil
		}
		if err != nil && !errors.Is(err, providers.ErrNotFound) {
			return fmt.Errorf("بررسی موجودی Lightsail انجام نشد: %w", err)
		}
		if err == nil && (ip.ARN != link.ARN || ip.Name != link.Name || ip.Address != link.Address) {
			return awsIPConflict("در حال بررسی نتیجه، هویت IP در AWS تغییر کرد")
		}
		if operationFailure != nil {
			return operationFailure
		}
		if !poll || (err == nil && ip.AttachedTo != "") {
			break
		}
		if err := sleep(ctx, max(10*time.Millisecond, min(3*time.Second, o.RetryDelay))); err != nil {
			break
		}
	}
	return errors.New("آزادسازی هنوز در AWS تأیید نشده است. از «بررسی نتیجه» برای خواندن دوبارهٔ وضعیت استفاده کنید")
}

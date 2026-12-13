package orchestrator

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

type awsIPTestCloud struct {
	*mockLightsailIPs
	listErr, readErr, releaseErr error
	releaseRemoves               bool
	releaseCalls, operationCalls int
}

func (m *awsIPTestCloud) ListStaticIPs(context.Context, string, string) ([]providers.LightsailStaticIP, error) {
	out := make([]providers.LightsailStaticIP, 0, len(m.ips))
	for _, ip := range m.ips {
		out = append(out, ip)
	}
	return out, m.listErr
}

func (m *awsIPTestCloud) GetStaticIP(ctx context.Context, ref, identity, name string) (providers.LightsailStaticIP, error) {
	if m.readErr != nil {
		return providers.LightsailStaticIP{}, m.readErr
	}
	return m.mockLightsailIPs.GetStaticIP(ctx, ref, identity, name)
}

func (m *awsIPTestCloud) ChangeStaticIP(ctx context.Context, ref, identity string, action providers.LightsailIPAction, ip providers.LightsailStaticIP) ([]string, error) {
	if action != providers.LightsailReleaseIP {
		return m.mockLightsailIPs.ChangeStaticIP(ctx, ref, identity, action, ip)
	}
	m.releaseCalls++
	if m.releaseRemoves {
		delete(m.ips, ip.Name)
	}
	if m.releaseErr != nil {
		return nil, m.releaseErr
	}
	return []string{"release-op"}, nil
}

func (m *awsIPTestCloud) StaticIPOperation(_ context.Context, _, _, operation string) (bool, error) {
	m.operationCalls++
	return operation == "release-op", nil
}

const awsIPTestPrefix = "arn:aws:lightsail:us-east-1:123456789012:"

func setupAWSIPRelease(t *testing.T) (*Orchestrator, *awsIPTestCloud, *models.Server, providers.LightsailStaticIP) {
	t.Helper()
	o, cloud, _, s := setupLightsailIPs(t, false, false)
	s.AWSIdentity = awsIPTestPrefix + "Instance/first-immutable-id"
	if err := o.DB.Model(s).Update("aws_identity", s.AWSIdentity).Error; err != nil {
		t.Fatal(err)
	}
	if err := o.DB.Preload("ProviderAccount").First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	instance := cloud.instances[s.ProviderRef]
	instance.Identity = s.AWSIdentity
	cloud.instances[s.ProviderRef] = instance
	ip := providers.LightsailStaticIP{Name: "previous", ARN: awsIPTestPrefix + "StaticIp/previous", Address: "198.51.100.40"}
	cloud.ips[ip.Name] = ip
	if err := o.rememberLightsailIP(s, ip, false); err != nil {
		t.Fatal(err)
	}
	m := &awsIPTestCloud{mockLightsailIPs: cloud, releaseRemoves: true}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return m, nil }
	return o, m, s, ip
}

func TestAWSIPInventorySeparatesAccountAddresses(t *testing.T) {
	o, cloud, s, prior := setupAWSIPRelease(t)
	current := providers.LightsailStaticIP{Name: "current", ARN: awsIPTestPrefix + "StaticIp/current", Address: s.IPv4, AttachedTo: "first"}
	unknown := providers.LightsailStaticIP{Name: "microserver-1-by-name-alone", ARN: awsIPTestPrefix + "StaticIp/unknown", Address: "198.51.100.41"}
	other := providers.LightsailStaticIP{Name: "other", ARN: awsIPTestPrefix + "StaticIp/other", Address: "198.51.100.42", AttachedTo: "another"}
	legacy := providers.LightsailStaticIP{Name: "legacy", ARN: awsIPTestPrefix + "StaticIp/legacy", Address: "198.51.100.43"}
	for _, ip := range []providers.LightsailStaticIP{current, unknown, other, legacy} {
		cloud.ips[ip.Name] = ip
	}
	s.AWSOperation = `{"Phase":"complete","Lightsail":{"Original":{"Name":"legacy","ARN":"` + legacy.ARN + `","Address":"` + legacy.Address + `","AttachedTo":"first"}}}`
	got, err := o.ReadAWSIPs(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentIPv4 != s.IPv4 || got.Region != s.Region || got.AWSAccountID != "123456789012" ||
		len(got.Attached) != 1 || got.Attached[0].ID != current.ARN ||
		len(got.Detached) != 2 || got.Detached[0].ID != prior.ARN || !got.Detached[0].CanRelease || got.Detached[1].ID != legacy.ARN ||
		len(got.AccountUnknown) != 1 || got.AccountUnknown[0].ID != unknown.ARN || !got.AccountUnknown[0].CanRelease {
		t.Fatalf("unexpected inventory: %+v", got)
	}
	if _, err := o.QueueAWSIPRelease(s.ID, unknown.ARN, unknown.Address, false, "test"); !errors.Is(err, ErrAWSIPConflict) {
		t.Fatalf("unproven address accepted: %v", err)
	}
	if cloud.releaseCalls != 0 {
		t.Fatalf("release requests for account inventory: %d", cloud.releaseCalls)
	}
	cloud.listErr = errors.New("AccessDeniedException")
	if got, err := o.ReadAWSIPs(context.Background(), s); got != nil || !errors.Is(err, cloud.listErr) {
		t.Fatalf("permission error was hidden by inventory: %+v %v", got, err)
	}
}

func TestLightsailAccountIPReleaseDoesNotAssignAnInstance(t *testing.T) {
	o, cloud, s, _ := setupAWSIPRelease(t)
	ip := providers.LightsailStaticIP{Name: "unattributed", ARN: awsIPTestPrefix + "StaticIp/unattributed", Address: "198.51.100.70"}
	cloud.ips[ip.Name] = ip
	// Clearing an unrelated detached address can unblock a rotation stalled by quota.
	if err := o.DB.Model(s).Update("aws_operation", `{"Phase":"static_allocate","Lightsail":{"Candidate":{"Name":"different"}}}`).Error; err != nil {
		t.Fatal(err)
	}
	inventory, err := o.ReadAWSIPs(context.Background(), s)
	if err != nil || len(inventory.AccountUnknown) != 1 || !inventory.AccountUnknown[0].CanRelease {
		t.Fatalf("unattributed address is unavailable: %+v %v", inventory, err)
	}
	job, err := o.QueueAWSAccountIPRelease(s.ID, ip.ARN, ip.Address, ip.Name, false, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone || cloud.releaseCalls != 1 || cloud.operationCalls != 1 {
		t.Fatalf("release=%d confirm=%d job=%+v", cloud.releaseCalls, cloud.operationCalls, result)
	}
	var release models.LightsailIPLink
	if err := o.DB.First(&release, "arn = ?", ip.ARN).Error; err != nil {
		t.Fatal(err)
	}
	if release.InstanceARN != "" || !release.ReleaseRequested {
		t.Fatalf("account release changed attribution or lost the journal: %+v", release)
	}
}

func TestLightsailAccountIPReleaseProtectsOtherServers(t *testing.T) {
	for _, test := range []string{"ledger", "legacy", "queued-candidate", "attached", "publication", "replaced-arn", "denied-read"} {
		t.Run(test, func(t *testing.T) {
			o, cloud, s, _ := setupAWSIPRelease(t)
			ip := providers.LightsailStaticIP{Name: "unattributed", ARN: awsIPTestPrefix + "StaticIp/unattributed", Address: "198.51.100.71"}
			cloud.ips[ip.Name] = ip
			other := models.Server{
				Name: "other", ProviderRef: "us-east-1/other", Region: "us-east-1", Status: models.ServerActive,
				ProviderAccountID: s.ProviderAccountID, AWSIdentity: awsIPTestPrefix + "Instance/other",
			}
			unlock := o.awsLock(s.ID)
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			job, err := o.QueueAWSAccountIPRelease(s.ID, ip.ARN, ip.Address, ip.Name, false, "test")
			if err != nil {
				t.Fatal(err)
			}
			switch test {
			case "ledger":
				link := models.LightsailIPLink{ARN: ip.ARN, Name: ip.Name, Address: ip.Address, InstanceARN: other.AWSIdentity}
				if err := o.DB.Create(&link).Error; err != nil {
					t.Fatal(err)
				}
			case "legacy":
				other.LightsailStaticIPARN, other.LightsailStaticIPName = ip.ARN, ip.Name
			case "queued-candidate":
				other.AWSOperation = `{"Phase":"static_allocate","Lightsail":{"Candidate":{"Name":"unattributed"}}}`
			case "attached":
				ip.AttachedTo = "other"
				cloud.ips[ip.Name] = ip
			case "publication":
				other.UploadedIP = ip.Address
			case "replaced-arn":
				ip.ARN += "-new"
				cloud.ips[ip.Name] = ip
			case "denied-read":
				cloud.readErr = errors.New("AccessDeniedException")
			}
			if err := o.DB.Create(&other).Error; err != nil {
				t.Fatal(err)
			}
			unlock()
			unlock = nil
			if result := waitJob(t, o, job.ID); result.Status != models.JobFailed || cloud.releaseCalls != 0 {
				t.Fatalf("unsafe account release: calls=%d, job=%+v", cloud.releaseCalls, result)
			}
		})
	}
}

func TestLightsailAccountIPReleaseRechecksWithoutRetry(t *testing.T) {
	o, cloud, s, _ := setupAWSIPRelease(t)
	ip := providers.LightsailStaticIP{Name: "unattributed", ARN: awsIPTestPrefix + "StaticIp/unattributed", Address: "198.51.100.72"}
	cloud.ips[ip.Name] = ip
	if _, err := o.QueueAWSAccountIPRelease(s.ID, ip.ARN, ip.Address, ip.Name, true, "test"); !errors.Is(err, ErrAWSIPConflict) {
		t.Fatalf("check without a request was queued: %v", err)
	}
	cloud.releaseErr, cloud.releaseRemoves = io.ErrUnexpectedEOF, false
	job, err := o.QueueAWSAccountIPRelease(s.ID, ip.ARN, ip.Address, ip.Name, false, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobFailed || cloud.releaseCalls != 1 {
		t.Fatalf("expected an unconfirmed release: calls=%d job=%+v", cloud.releaseCalls, result)
	}
	inventory, err := o.ReadAWSIPs(context.Background(), s)
	if err != nil || len(inventory.AccountUnknown) != 1 || !inventory.AccountUnknown[0].ReleasePending || inventory.AccountUnknown[0].CanRelease {
		t.Fatalf("pending account release was not visible: %+v %v", inventory, err)
	}
	delete(cloud.ips, ip.Name)
	recheck, err := o.QueueAWSAccountIPRelease(s.ID, ip.ARN, ip.Address, ip.Name, true, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, recheck.ID); result.Status != models.JobDone || cloud.releaseCalls != 1 {
		t.Fatalf("expected read-only reconciliation: calls=%d job=%+v", cloud.releaseCalls, result)
	}
}

func TestLightsailIPReleaseConfirmsOperationAndInventory(t *testing.T) {
	o, cloud, s, ip := setupAWSIPRelease(t)
	job, err := o.QueueAWSIPRelease(s.ID, ip.ARN, ip.Address, false, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatalf("job failed: %+v", result)
	}
	var link models.LightsailIPLink
	if err := o.DB.First(&link, "arn = ?", ip.ARN).Error; err != nil {
		t.Fatal(err)
	}
	if cloud.releaseCalls != 1 || cloud.operationCalls != 1 || !link.ReleaseRequested || len(link.OperationIDs) != 1 {
		t.Fatalf("release=%d confirm=%d link=%+v", cloud.releaseCalls, cloud.operationCalls, link)
	}
	got, err := o.ReadAWSIPs(context.Background(), s)
	if err != nil || len(got.Detached) != 0 {
		t.Fatalf("released IP still in inventory: %+v %v", got, err)
	}
}

func TestLightsailIPReleaseRechecksProtectedAddresses(t *testing.T) {
	for _, test := range []string{"attached", "current-live", "published", "cleanup", "new-arn", "changed-address", "wrong-account", "wrong-region", "rotation", "rotation-queued", "read-denied"} {
		t.Run(test, func(t *testing.T) {
			o, cloud, s, ip := setupAWSIPRelease(t)
			// Pause dispatch on the same lock used by power and rotation
			// so each change takes effect after queue admission.
			unlock := o.awsLock(s.ID)
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			job, err := o.QueueAWSIPRelease(s.ID, ip.ARN, ip.Address, false, "test")
			if err != nil {
				t.Fatal(err)
			}
			switch test {
			case "attached":
				ip.AttachedTo = "another"
				cloud.ips[ip.Name] = ip
			case "current-live", "wrong-account", "wrong-region":
				instance := cloud.instances[s.ProviderRef]
				switch test {
				case "current-live":
					instance.IPv4 = ip.Address
				case "wrong-account":
					instance.Identity = strings.Replace(instance.Identity, "123456789012", "111111111111", 1)
				case "wrong-region":
					instance.Region = "us-west-2"
				}
				cloud.instances[s.ProviderRef] = instance
			case "published":
				if err := o.DB.Model(s).Update("uploaded_ip", ip.Address).Error; err != nil {
					t.Fatal(err)
				}
			case "cleanup":
				if err := o.DB.Create(&models.PanelCleanup{Address: ip.Address, DestID: 11}).Error; err != nil {
					t.Fatal(err)
				}
			case "new-arn":
				ip.ARN += "-recreated"
				cloud.ips[ip.Name] = ip
			case "changed-address":
				ip.Address = "198.51.100.48"
				cloud.ips[ip.Name] = ip
			case "rotation":
				if err := o.DB.Model(s).Update("aws_operation", `{"Phase":"static_detach_original"}`).Error; err != nil {
					t.Fatal(err)
				}
			case "rotation-queued":
				if _, err := o.Engine.CreateQueued(o.DB, KindAWSPower, &s.ID, awsPowerParams{Action: "rotate"}, "test"); err != nil {
					t.Fatal(err)
				}
			case "read-denied":
				cloud.readErr = errors.New("AccessDeniedException")
			}
			unlock()
			unlock = nil
			result := waitJob(t, o, job.ID)
			if result.Status != models.JobFailed || cloud.releaseCalls != 0 {
				t.Fatalf("unsafe release: calls=%d, job=%+v", cloud.releaseCalls, result)
			}
			if test == "read-denied" && !strings.Contains(result.Error, "AccessDeniedException") {
				t.Fatalf("permission error missing from job: %s", result.Error)
			}
		})
	}
}

func TestLightsailIPReleaseDoesNotReplayAfterLostResponse(t *testing.T) {
	for _, applied := range []bool{false, true} {
		name := "not-yet-applied"
		if applied {
			name = "applied"
		}
		t.Run(name, func(t *testing.T) {
			o, cloud, s, ip := setupAWSIPRelease(t)
			cloud.releaseErr, cloud.releaseRemoves = io.ErrUnexpectedEOF, applied
			job, err := o.QueueAWSIPRelease(s.ID, ip.ARN, ip.Address, false, "test")
			if err != nil {
				t.Fatal(err)
			}
			want := models.JobFailed
			if applied {
				want = models.JobDone
			}
			if result := waitJob(t, o, job.ID); result.Status != want || cloud.releaseCalls != 1 {
				t.Fatalf("lost response: release=%d job=%+v", cloud.releaseCalls, result)
			}
			check, err := o.QueueAWSIPRelease(s.ID, ip.ARN, ip.Address, true, "test")
			if err != nil {
				t.Fatal(err)
			}
			if result := waitJob(t, o, check.ID); result.Status != want || cloud.releaseCalls != 1 {
				t.Fatalf("recheck replayed release: release=%d job=%+v", cloud.releaseCalls, result)
			}
			if applied {
				return
			}
			delete(cloud.ips, ip.Name)
			replay, err := o.QueueAWSIPRelease(s.ID, ip.ARN, ip.Address, false, "test")
			if err != nil {
				t.Fatal(err)
			}
			if result := waitJob(t, o, replay.ID); result.Status != models.JobDone || cloud.releaseCalls != 1 {
				t.Fatalf("second submission replayed release: release=%d job=%+v", cloud.releaseCalls, result)
			}
		})
	}
}

type ec2InventoryCloud struct {
	*mockAWS
	addresses []providers.EC2ElasticAddress
}

func (m *ec2InventoryCloud) ListElasticAddresses(context.Context, providers.AWSInstance) ([]providers.EC2ElasticAddress, error) {
	return m.addresses, nil
}

func TestAWSIPInventoryEC2ReadOnly(t *testing.T) {
	o, base, _, _, _, s := setupAWS(t, "aws_ec2")
	s.AWSIdentity = "arn:aws:ec2:us-east-1:123456789012:instance/first"
	if err := o.DB.Model(s).Update("aws_identity", s.AWSIdentity).Error; err != nil {
		t.Fatal(err)
	}
	if err := o.DB.Preload("ProviderAccount").First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	instance := base.instances[s.ProviderRef]
	instance.Identity, instance.Issue = s.AWSIdentity, "Elastic IP is attached"
	base.instances[s.ProviderRef] = instance
	cloud := &ec2InventoryCloud{base, []providers.EC2ElasticAddress{
		{AllocationID: "eipalloc-free", Address: "198.51.100.40"},
		{AllocationID: "eipalloc-this", Address: s.IPv4, OnInstance: true, Associated: true},
		{AllocationID: "eipalloc-other", Address: "198.51.100.42", Associated: true},
	}}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return cloud, nil }
	inventory, err := o.ReadAWSIPs(context.Background(), s)
	if err != nil || len(inventory.Detached) != 0 || len(inventory.Attached) != 1 || len(inventory.AccountUnknown) != 1 ||
		inventory.Attached[0].ID != "eipalloc-this" || inventory.AccountUnknown[0].ID != "eipalloc-free" {
		t.Fatalf("unexpected EC2 inventory: %+v %v", inventory, err)
	}
	if _, err := o.QueueAWSIPRelease(s.ID, "eipalloc-free", "198.51.100.40", false, "test"); !errors.Is(err, ErrAWSIPConflict) {
		t.Fatalf("EC2 release was not rejected: %v", err)
	}
}

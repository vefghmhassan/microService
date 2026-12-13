package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lightsail"
	lightsailtypes "github.com/aws/aws-sdk-go-v2/service/lightsail/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

const (
	RotateStopStart         = "stop_start"
	RotateLightsailStaticIP = "lightsail_static_ip"
	AWSNoPublicIPv4         = "A public IPv4 address is required"
)

var ErrAWSAttachOnly = errors.New("AWS supports attaching existing instances only")
var awsRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+)+-[0-9]+$`)

func IsAWS(typ string) bool { return typ == "aws_ec2" || typ == "aws_lightsail" }

type AWSInstance struct {
	Instance
	Identity          string `json:"identity"`
	Issue             string `json:"issue,omitempty"`
	StaticIPv4        bool   `json:"static_ipv4,omitempty"`
	networkInterfaces []string
}

type AWSLifecycle interface {
	Existing(context.Context, string) ([]AWSInstance, error)
	Inspect(context.Context, string) (AWSInstance, error)
	Stop(context.Context, string, string) error
	Start(context.Context, string, string) error
	Purge(context.Context, string, string) error
}

// AWSHostKeys retrieves SSH host fingerprints through the authenticated AWS API.
type AWSHostKeys interface {
	HostFingerprints(context.Context, string) ([]string, error)
}

var awsHostFingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

func ec2HostFingerprints(console string) []string {
	const start = "-----BEGIN SSH HOST KEY FINGERPRINTS-----"
	const end = "-----END SSH HOST KEY FINGERPRINTS-----"
	_, last, ok := strings.Cut(console, start)
	if !ok {
		return nil
	}
	for strings.Contains(last, start) {
		_, last, _ = strings.Cut(last, start)
	}
	block, _, ok := strings.Cut(last, end)
	if !ok {
		return nil
	}
	var fingerprints []string
	for _, field := range strings.Fields(block) {
		if awsHostFingerprint.MatchString(field) {
			fingerprints = append(fingerprints, field)
		}
	}
	return fingerprints
}

func (p *awsProvider) HostFingerprints(ctx context.Context, ref string) ([]string, error) {
	cfg, id, err := p.target(ref)
	if err != nil {
		return nil, err
	}
	if p.typ == "aws_ec2" {
		var result struct {
			ID     string `xml:"instanceId"`
			Output string `xml:"output"`
		}
		if err := ec2Query(ctx, cfg, "GetConsoleOutput", url.Values{"InstanceId": {id}}, &result); err != nil {
			return nil, err
		}
		if result.ID != id {
			return nil, errors.New("unexpected instance in EC2 console output")
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(result.Output))
		if err != nil {
			return nil, errors.New("invalid EC2 console output")
		}
		return ec2HostFingerprints(string(data)), nil
	}
	access, err := lightsail.NewFromConfig(cfg).GetInstanceAccessDetails(ctx, &lightsail.GetInstanceAccessDetailsInput{
		InstanceName: aws.String(id), Protocol: lightsailtypes.InstanceAccessProtocolSsh,
	})
	if err != nil {
		return nil, err
	}
	if access.AccessDetails == nil || aws.ToString(access.AccessDetails.InstanceName) != id {
		return nil, errors.New("unexpected instance in Lightsail access details")
	}
	var fingerprints []string
	now := time.Now()
	for _, key := range access.AccessDetails.HostKeys {
		if (key.NotValidBefore != nil && key.NotValidBefore.After(now)) || (key.NotValidAfter != nil && !key.NotValidAfter.After(now)) {
			continue
		}
		fp := strings.TrimRight(aws.ToString(key.FingerprintSHA256), "=")
		if !strings.HasPrefix(fp, "SHA256:") {
			fp = "SHA256:" + fp
		}
		if awsHostFingerprint.MatchString(fp) {
			fingerprints = append(fingerprints, fp)
		}
	}
	return fingerprints, nil
}

type awsProvider struct {
	typ string
	cfg aws.Config
}

func init() {
	for _, d := range []Descriptor{
		{Type: "aws_ec2", Name: "AWS EC2", Docs: "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/"},
		{Type: "aws_lightsail", Name: "AWS Lightsail", Docs: "https://docs.aws.amazon.com/lightsail/2016-11-28/api-reference/"},
	} {
		d.Capabilities.RotateMethod = RotateStopStart
		d.Fields = []Field{
			{Key: "access_key_id", Label: "Access key ID", Secret: true},
			{Key: "secret_access_key", Label: "Secret access key", Secret: true},
			{Key: "session_token", Label: "Session token", Secret: true, Optional: true},
		}
		Register(d, func(raw json.RawMessage) (Provider, error) {
			var c map[string]string
			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, err
			}
			if c["access_key_id"] == "" || c["secret_access_key"] == "" {
				return nil, errors.New("AWS access key ID and secret access key are required")
			}
			return &awsProvider{typ: d.Type, cfg: aws.Config{
				Region:      "us-east-1",
				Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(c["access_key_id"], c["secret_access_key"], c["session_token"])),
			}}, nil
		})
	}
}

func (p *awsProvider) Type() string               { return p.typ }
func (p *awsProvider) Capabilities() Capabilities { return Capabilities{RotateMethod: RotateStopStart} }
func (p *awsProvider) Validate(ctx context.Context) error {
	_, err := sts.NewFromConfig(p.cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	return err
}

func (p *awsProvider) Regions(ctx context.Context) ([]Option, error) {
	var out []Option
	if p.typ == "aws_ec2" {
		var result struct {
			Regions []struct {
				Name string `xml:"regionName"`
			} `xml:"regionInfo>item"`
		}
		if err := ec2Query(ctx, p.cfg, "DescribeRegions", url.Values{}, &result); err != nil {
			return nil, err
		}
		for _, region := range result.Regions {
			out = append(out, Option{ID: region.Name, Name: region.Name})
		}
	} else {
		r, err := lightsail.NewFromConfig(p.cfg).GetRegions(ctx, &lightsail.GetRegionsInput{IncludeAvailabilityZones: aws.Bool(true)})
		if err != nil {
			return nil, err
		}
		for _, v := range r.Regions {
			region := Option{ID: string(v.Name), Name: aws.ToString(v.DisplayName)}
			for _, zone := range v.AvailabilityZones {
				name, state := aws.ToString(zone.ZoneName), aws.ToString(zone.State)
				if name != "" && (state == "" || state == "available") {
					region.Zones = append(region.Zones, name)
				}
			}
			slices.Sort(region.Zones)
			out = append(out, region)
		}
	}
	return out, nil
}

func (p *awsProvider) Plans(context.Context, string) ([]Option, error) { return nil, ErrAWSAttachOnly }
func (p *awsProvider) Create(context.Context, CreateRequest) (*Instance, error) {
	return nil, ErrAWSAttachOnly
}
func (p *awsProvider) Delete(context.Context, string) error    { return ErrAWSAttachOnly }
func (p *awsProvider) ReleaseIP(context.Context, string) error { return ErrAWSAttachOnly }
func (p *awsProvider) RotateIP(context.Context, *Instance, RotateOptions) (*RotateResult, error) {
	return nil, ErrAWSAttachOnly
}

func (p *awsProvider) Get(ctx context.Context, ref string) (*Instance, error) {
	i, err := p.Inspect(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &i.Instance, nil
}

func (p *awsProvider) region(region string) (aws.Config, error) {
	cfg := p.cfg
	if !awsRegion.MatchString(region) || strings.HasPrefix(region, "cn-") || strings.HasPrefix(region, "us-gov-") {
		return cfg, errors.New("invalid AWS commercial region")
	}
	cfg.Region = region
	return cfg, nil
}

func (p *awsProvider) target(ref string) (aws.Config, string, error) {
	region, id, _ := strings.Cut(ref, "/")
	cfg, err := p.region(region)
	if err == nil && (id == "" || len(id) > 255 || strings.Contains(id, "/")) {
		err = errors.New("invalid AWS instance reference")
	}
	return cfg, id, err
}

func (p *awsProvider) Existing(ctx context.Context, region string) ([]AWSInstance, error) {
	cfg, err := p.region(region)
	if err != nil {
		return nil, err
	}
	out := []AWSInstance{}
	if p.typ == "aws_ec2" {
		token := ""
		seen := map[string]bool{}
		for {
			page, err := describeEC2(ctx, cfg, "", token)
			if err != nil {
				return nil, err
			}
			out = append(out, ec2Instances(page, region)...)
			token = page.NextToken
			if token == "" {
				break
			}
			if seen[token] {
				return nil, errors.New("EC2 repeated a pagination token")
			}
			seen[token] = true
		}
	} else {
		client := lightsail.NewFromConfig(cfg)
		input := &lightsail.GetInstancesInput{}
		for {
			page, err := client.GetInstances(ctx, input)
			if err != nil {
				return nil, err
			}
			for _, v := range page.Instances {
				out = append(out, lightsailInstance(v, region))
			}
			if aws.ToString(page.NextPageToken) == "" {
				break
			}
			input.PageToken = page.NextPageToken
		}
	}
	return out, nil
}

func (p *awsProvider) Inspect(ctx context.Context, ref string) (AWSInstance, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cfg, id, err := p.target(ref)
	if err != nil {
		return AWSInstance{}, err
	}
	if p.typ == "aws_ec2" {
		r, err := describeEC2(ctx, cfg, id, "")
		if err != nil {
			return AWSInstance{}, awsInstanceError(err)
		}
		for _, item := range ec2Instances(r, cfg.Region) {
			if item.Ref == ref {
				return item, nil
			}
		}
		return AWSInstance{}, ErrNotFound
	}
	r, err := lightsail.NewFromConfig(cfg).GetInstance(ctx, &lightsail.GetInstanceInput{InstanceName: aws.String(id)})
	if err != nil {
		return AWSInstance{}, awsInstanceError(err)
	}
	if r.Instance == nil {
		return AWSInstance{}, ErrNotFound
	}
	return lightsailInstance(*r.Instance, cfg.Region), nil
}

func ec2Instances(page ec2Page, region string) []AWSInstance {
	var out []AWSInstance
	for _, res := range page.Reservations {
		for _, v := range res.Instances {
			if v.State == "terminated" {
				continue
			}
			i := AWSInstance{Instance: Instance{
				Ref: region + "/" + v.ID, Name: v.ID, Region: region, Status: v.State, IPv4: v.IPv4,
			}}
			if res.OwnerID != "" && v.ID != "" {
				i.Identity = fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", region, res.OwnerID, v.ID)
			}
			for _, t := range v.Tags {
				if t.Key == "Name" && t.Value != "" {
					i.Name = t.Value
				}
			}
			if v.RootDevice != "ebs" {
				i.Issue = "EC2 requires an EBS root volume"
			}
			if v.Lifecycle != "" {
				i.Issue = "EC2 requires an on-demand instance"
			}
			for _, n := range v.Interfaces {
				if n.ID != "" {
					i.networkInterfaces = append(i.networkInterfaces, n.ID)
				}
				if n.Association.elasticIP() || n.Association.CarrierIP != nil || n.Association.CustomerOwnIP != nil {
					i.Issue = "Elastic IP is attached"
				}
				for _, a := range n.PrivateAddresses {
					if a.Association.elasticIP() {
						i.Issue = "Elastic IP is attached"
					}
				}
			}
			i.checkAddress()
			out = append(out, i)
		}
	}
	return out
}

func lightsailInstance(v lightsailtypes.Instance, region string) AWSInstance {
	name := aws.ToString(v.Name)
	state := ""
	if v.State != nil {
		state = aws.ToString(v.State.Name)
	}
	i := AWSInstance{Instance: Instance{
		Ref: region + "/" + name, Name: name, Region: region, Status: state, IPv4: aws.ToString(v.PublicIpAddress),
	}, Identity: aws.ToString(v.Arn), StaticIPv4: aws.ToBool(v.IsStaticIp)}
	i.checkAddress()
	return i
}

func (i *AWSInstance) checkAddress() {
	if i.Issue == "" && i.Status == "running" && net.ParseIP(i.IPv4).To4() == nil {
		i.Issue = AWSNoPublicIPv4
	}
}

func awsInstanceError(err error) error {
	var a smithy.APIError
	if errors.As(err, &a) {
		switch a.ErrorCode() {
		case "InvalidInstanceID.NotFound", "NotFoundException":
			return fmt.Errorf("%w: %s", ErrNotFound, a.ErrorMessage())
		}
	}
	return err
}

func (p *awsProvider) Stop(ctx context.Context, ref, identity string) error {
	return p.change(ctx, ref, identity, "stop")
}
func (p *awsProvider) Start(ctx context.Context, ref, identity string) error {
	return p.change(ctx, ref, identity, "start")
}
func (p *awsProvider) Purge(ctx context.Context, ref, identity string) error {
	return p.change(ctx, ref, identity, "purge")
}

func (p *awsProvider) change(ctx context.Context, ref, identity, action string) error {
	i, err := p.Inspect(ctx, ref)
	if err != nil {
		return err
	}
	if identity == "" || i.Identity != identity {
		return errors.New("AWS instance identity changed")
	}
	if action != "purge" && i.Issue != "" {
		return errors.New(i.Issue)
	}
	cfg, id, err := p.target(ref)
	if err != nil {
		return err
	}
	if p.typ == "aws_ec2" {
		params := url.Values{"InstanceId.1": {id}}
		switch action {
		case "stop":
			err = ec2Query(ctx, cfg, "StopInstances", params, nil)
		case "start":
			err = ec2Query(ctx, cfg, "StartInstances", params, nil)
		case "purge":
			if i.Status != "shutting-down" {
				err = ec2Query(ctx, cfg, "TerminateInstances", params, nil)
			}
			if err == nil {
				err = p.waitForAWSRemoval(ctx, ref, identity, 15*time.Second)
			}
		}
	} else {
		c := lightsail.NewFromConfig(cfg)
		switch action {
		case "stop":
			_, err = c.StopInstance(ctx, &lightsail.StopInstanceInput{InstanceName: aws.String(id)})
		case "start":
			_, err = c.StartInstance(ctx, &lightsail.StartInstanceInput{InstanceName: aws.String(id)})
		case "purge":
			_, err = c.DeleteInstance(ctx, &lightsail.DeleteInstanceInput{InstanceName: aws.String(id)})
			if err == nil {
				err = p.waitForAWSRemoval(ctx, ref, identity, 3*time.Second)
			}
		}
	}
	return awsInstanceError(err)
}

func (p *awsProvider) waitForAWSRemoval(ctx context.Context, ref, identity string, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return poll(ctx, interval, 5*time.Minute, func() (bool, error) {
		current, err := p.Inspect(ctx, ref)
		if errors.Is(err, ErrNotFound) {
			return true, nil
		}
		return err == nil && current.Identity != identity, err
	})
}

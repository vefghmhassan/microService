package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/lightsail"
	lightsailtypes "github.com/aws/aws-sdk-go-v2/service/lightsail/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

const RotateStopStart = "stop_start"
const AWSNoPublicIPv4 = "A dynamic public IPv4 address is required"

var ErrAWSAttachOnly = errors.New("AWS supports attaching existing instances only")
var awsRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+)+-[0-9]+$`)

func IsAWS(typ string) bool { return typ == "aws_ec2" || typ == "aws_lightsail" }

type AWSInstance struct {
	Instance
	Identity string `json:"identity"`
	Issue    string `json:"issue,omitempty"`
}

type AWSLifecycle interface {
	Existing(context.Context, string) ([]AWSInstance, error)
	Inspect(context.Context, string) (AWSInstance, error)
	Stop(context.Context, string, string) error
	Start(context.Context, string, string) error
	Purge(context.Context, string, string) error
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
		r, err := ec2.NewFromConfig(p.cfg).DescribeRegions(ctx, &ec2.DescribeRegionsInput{})
		if err != nil {
			return nil, err
		}
		for _, v := range r.Regions {
			id := aws.ToString(v.RegionName)
			out = append(out, Option{ID: id, Name: id})
		}
	} else {
		r, err := lightsail.NewFromConfig(p.cfg).GetRegions(ctx, &lightsail.GetRegionsInput{})
		if err != nil {
			return nil, err
		}
		for _, v := range r.Regions {
			out = append(out, Option{ID: string(v.Name), Name: aws.ToString(v.DisplayName)})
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
		pages := ec2.NewDescribeInstancesPaginator(ec2.NewFromConfig(cfg), &ec2.DescribeInstancesInput{})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			out = append(out, ec2Instances(page, region)...)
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
		r, err := ec2.NewFromConfig(cfg).DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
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

func ec2Instances(r *ec2.DescribeInstancesOutput, region string) []AWSInstance {
	var out []AWSInstance
	for _, res := range r.Reservations {
		for _, v := range res.Instances {
			id := aws.ToString(v.InstanceId)
			state := ""
			if v.State != nil {
				state = string(v.State.Name)
			}
			if state == "terminated" {
				continue
			}
			i := AWSInstance{Instance: Instance{
				Ref: region + "/" + id, Name: id, Region: region, Status: state, IPv4: aws.ToString(v.PublicIpAddress),
			}}
			if owner := aws.ToString(res.OwnerId); owner != "" && id != "" {
				i.Identity = fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", region, owner, id)
			}
			for _, t := range v.Tags {
				if aws.ToString(t.Key) == "Name" && aws.ToString(t.Value) != "" {
					i.Name = aws.ToString(t.Value)
				}
			}
			if v.RootDeviceType != ec2types.DeviceTypeEbs {
				i.Issue = "EC2 requires an EBS root volume"
			}
			if v.InstanceLifecycle != "" {
				i.Issue = "EC2 requires an on-demand instance"
			}
			for _, n := range v.NetworkInterfaces {
				if n.Association != nil && (elasticIP(n.Association.IpOwnerId) || n.Association.CarrierIp != nil || n.Association.CustomerOwnedIp != nil) {
					i.Issue = "Elastic IP is attached"
				}
				for _, a := range n.PrivateIpAddresses {
					if a.Association != nil && elasticIP(a.Association.IpOwnerId) {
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
	}, Identity: aws.ToString(v.Arn)}
	if aws.ToBool(v.IsStaticIp) {
		i.Issue = "Static IP is attached"
	}
	i.checkAddress()
	return i
}

func elasticIP(owner *string) bool {
	value := aws.ToString(owner)
	return value != "" && value != "amazon"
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
		c := ec2.NewFromConfig(cfg)
		switch action {
		case "stop":
			_, err = c.StopInstances(ctx, &ec2.StopInstancesInput{InstanceIds: []string{id}})
		case "start":
			_, err = c.StartInstances(ctx, &ec2.StartInstancesInput{InstanceIds: []string{id}})
		case "purge":
			if i.Status != "shutting-down" {
				_, err = c.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{id}})
			}
			if err == nil {
				err = ec2.NewInstanceTerminatedWaiter(c).Wait(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}}, 5*time.Minute)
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
				waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				err = poll(waitCtx, 3*time.Second, 5*time.Minute, func() (bool, error) {
					current, err := p.Inspect(waitCtx, ref)
					if errors.Is(err, ErrNotFound) {
						return true, nil
					}
					if err == nil && current.Identity != identity {
						return true, nil
					}
					return false, err
				})
			}
		}
	}
	return awsInstanceError(err)
}

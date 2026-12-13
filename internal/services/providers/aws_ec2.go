package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const ec2APIVersion = "2016-11-15"

// Use the EC2 Query API for this handful of operations. The SDK still
// supplies credentials, SigV4 and retry policy without compiling the full
// generated EC2 service.
func ec2Query(ctx context.Context, cfg aws.Config, action string, params url.Values, out any) error {
	params.Set("Action", action)
	params.Set("Version", ec2APIVersion)
	body := params.Encode()
	hash := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(hash[:])

	endpoint := aws.ToString(cfg.BaseEndpoint)
	if endpoint == "" {
		endpoint = "https://ec2." + cfg.Region + ".amazonaws.com/"
	}
	client := cfg.HTTPClient
	if client == nil {
		client = ec2HTTPClient
	}
	var retryer aws.Retryer = retry.NewStandard()
	if cfg.Retryer != nil {
		retryer = cfg.Retryer()
	}
	maxAttempts := retryer.MaxAttempts()
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	signer := v4.NewSigner()
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
		credentials, err := cfg.Credentials.Retrieve(ctx)
		if err != nil {
			return err
		}
		if err := signer.SignHTTP(ctx, credentials, req, digest, "ec2", cfg.Region, time.Now()); err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			err = readEC2Response(resp, action, out)
		}
		if err == nil {
			return nil
		}
		if attempt >= maxAttempts || ctx.Err() != nil || !retryer.IsErrorRetryable(err) {
			return fmt.Errorf("EC2 %s: %w", action, err)
		}
		delay, err := retryer.RetryDelay(attempt, err)
		if err != nil {
			return err
		}
		if err := awsSleep(ctx, delay); err != nil {
			return err
		}
	}
}

var ec2HTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func awsSleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func readEC2Response(resp *http.Response, action string, out any) error {
	defer resp.Body.Close()
	decoder := xml.NewDecoder(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var result struct {
			Errors []struct{ Code, Message string } `xml:"Errors>Error"`
		}
		if err := decoder.Decode(&result); err == nil && len(result.Errors) > 0 {
			e := result.Errors[0]
			return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: resp},
				Err: &smithy.GenericAPIError{Code: e.Code, Message: e.Message}}
		}
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: resp},
			Err: fmt.Errorf("%s", http.StatusText(resp.StatusCode))}
	}
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local != action+"Response" {
			return fmt.Errorf("unexpected XML response %s", start.Name.Local)
		}
		if out == nil {
			out = &struct{}{}
		}
		return decoder.DecodeElement(out, &start)
	}
}

type ec2Page struct {
	Reservations []struct {
		OwnerID   string        `xml:"ownerId"`
		Instances []ec2Instance `xml:"instancesSet>item"`
	} `xml:"reservationSet>item"`
	NextToken string `xml:"nextToken"`
}

type ec2Instance struct {
	ID         string `xml:"instanceId"`
	State      string `xml:"instanceState>name"`
	RootDevice string `xml:"rootDeviceType"`
	Lifecycle  string `xml:"instanceLifecycle"`
	IPv4       string `xml:"ipAddress"`
	Tags       []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
	Interfaces []struct {
		ID               string         `xml:"networkInterfaceId"`
		Association      ec2Association `xml:"association"`
		PrivateAddresses []struct {
			Association ec2Association `xml:"association"`
		} `xml:"privateIpAddressesSet>item"`
	} `xml:"networkInterfaceSet>item"`
}

type EC2ElasticAddress struct {
	AllocationID string
	Address      string
	OnInstance   bool
	Associated   bool
}

type EC2IPInventory interface {
	ListElasticAddresses(ctx context.Context, instance AWSInstance) ([]EC2ElasticAddress, error)
}

func (p *awsProvider) ListElasticAddresses(ctx context.Context, instance AWSInstance) ([]EC2ElasticAddress, error) {
	cfg, id, err := p.target(instance.Ref)
	if err != nil {
		return nil, err
	}
	if p.typ != "aws_ec2" {
		return nil, fmt.Errorf("Elastic IP inventory requires an EC2 account")
	}
	var response struct {
		Addresses []struct {
			AllocationID     string `xml:"allocationId"`
			AssociationID    string `xml:"associationId"`
			InstanceID       string `xml:"instanceId"`
			InterfaceID      string `xml:"networkInterfaceId"`
			InterfaceOwnerID string `xml:"networkInterfaceOwnerId"`
			PrivateIP        string `xml:"privateIpAddress"`
			PublicIP         string `xml:"publicIp"`
			CarrierIP        string `xml:"carrierIp"`
			CustomerOwnedIP  string `xml:"customerOwnedIp"`
			ServiceManaged   string `xml:"serviceManaged"`
		} `xml:"addressesSet>item"`
	}
	if err := ec2Query(ctx, cfg, "DescribeAddresses", url.Values{}, &response); err != nil {
		return nil, err
	}
	interfaces := make(map[string]bool, len(instance.networkInterfaces))
	for _, eni := range instance.networkInterfaces {
		interfaces[eni] = true
	}
	out := make([]EC2ElasticAddress, 0, len(response.Addresses))
	for _, a := range response.Addresses {
		ip, err := netip.ParseAddr(a.PublicIP)
		if err != nil || !ip.Is4() || a.AllocationID == "" || a.CarrierIP != "" || a.CustomerOwnedIP != "" {
			continue
		}
		out = append(out, EC2ElasticAddress{
			AllocationID: a.AllocationID, Address: ip.String(),
			OnInstance: a.InstanceID == id || (a.InstanceID == "" && interfaces[a.InterfaceID]),
			Associated: a.AssociationID != "" || a.InstanceID != "" || a.InterfaceID != "" ||
				a.InterfaceOwnerID != "" || a.PrivateIP != "" || a.ServiceManaged != "",
		})
	}
	return out, nil
}

type ec2Association struct {
	OwnerID       string  `xml:"ipOwnerId"`
	CarrierIP     *string `xml:"carrierIp"`
	CustomerOwnIP *string `xml:"customerOwnedIp"`
}

func (a ec2Association) elasticIP() bool {
	return a.OwnerID != "" && a.OwnerID != "amazon"
}

func describeEC2(ctx context.Context, cfg aws.Config, id, token string) (ec2Page, error) {
	params := url.Values{}
	if id != "" {
		params.Set("InstanceId.1", id)
	} else {
		params.Set("MaxResults", "100")
	}
	if token != "" {
		params.Set("NextToken", token)
	}
	var page ec2Page
	err := ec2Query(ctx, cfg, "DescribeInstances", params, &page)
	return page, err
}

package aws

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"k8s-eni-tagger/pkg/metrics"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"golang.org/x/time/rate"
	"math/rand/v2"
)

// EC2API defines the interface for EC2 operations used by this package
// This allows for mocking in tests
type EC2API interface {
	DescribeNetworkInterfaces(ctx context.Context, params *ec2.DescribeNetworkInterfacesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DeleteTags(ctx context.Context, params *ec2.DeleteTagsInput, optFns ...func(*ec2.Options)) (*ec2.DeleteTagsOutput, error)
}

// ENIInfo contains details about an Elastic Network Interface
type ENIInfo struct {
	ID            string
	SubnetID      string
	InterfaceType string
	IsShared      bool
	Description   string
	Tags          map[string]string
}

// Client defines the interface for AWS operations
type Client interface {
	GetENIInfoByIP(ctx context.Context, ip string) (*ENIInfo, error)
	GetENIInfosByIPs(ctx context.Context, ips []string) (map[string]*ENIInfo, error)
	TagENI(ctx context.Context, eniID string, tags map[string]string) error
	UntagENI(ctx context.Context, eniID string, tagKeys []string) error
	GetEC2Client() *ec2.Client
}

// AWSErrorCategory represents different categories of AWS errors
type AWSErrorCategory int

const (
	// AWSErrorUnknown - Unrecognized error
	AWSErrorUnknown AWSErrorCategory = iota
	// AWSErrorNotFound - Resource not found (permanent)
	AWSErrorNotFound
	// AWSErrorPermission - Permission/authorization error (permanent)
	AWSErrorPermission
	// AWSErrorRateLimit - Rate limiting/throttling (transient, retry)
	AWSErrorRateLimit
	// AWSErrorTemporary - Temporary/transient error (retry)
	AWSErrorTemporary
	// AWSErrorInvalidInput - Invalid input parameters (permanent)
	AWSErrorInvalidInput
)

// AWSErrorInfo contains categorized error information
type AWSErrorInfo struct {
	Category    AWSErrorCategory
	ErrorCode   string
	Message     string
	IsRetryable bool
}

// categorizeAWSError analyzes an AWS error and returns categorized information
func categorizeAWSError(err error) AWSErrorInfo {
	if err == nil {
		return AWSErrorInfo{Category: AWSErrorUnknown, IsRetryable: false}
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return AWSErrorInfo{
			Category:    AWSErrorTemporary,
			Message:     err.Error(),
			IsRetryable: netErr.Timeout(),
		}
	}

	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return AWSErrorInfo{
			Category:    AWSErrorUnknown,
			Message:     err.Error(),
			IsRetryable: false, // Unknown errors are not retryable by default
		}
	}

	errorCode := apiErr.ErrorCode()
	message := apiErr.Error()

	// Categorize based on error code
	switch errorCode {
	// Not found errors (permanent)
	case "InvalidNetworkInterfaceID.NotFound", "InvalidSubnetID.NotFound", "InvalidVpcID.NotFound":
		return AWSErrorInfo{
			Category:    AWSErrorNotFound,
			ErrorCode:   errorCode,
			Message:     message,
			IsRetryable: false,
		}

	// Permission errors (permanent)
	case "UnauthorizedOperation", "AccessDenied", "Forbidden":
		return AWSErrorInfo{
			Category:    AWSErrorPermission,
			ErrorCode:   errorCode,
			Message:     message,
			IsRetryable: false,
		}

	// Rate limiting errors (transient, retry)
	case "RequestLimitExceeded", "ThrottlingException", "Throttling", "TooManyRequestsException":
		return AWSErrorInfo{
			Category:    AWSErrorRateLimit,
			ErrorCode:   errorCode,
			Message:     message,
			IsRetryable: true,
		}

	// Invalid input errors (permanent)
	case "InvalidParameterValue", "InvalidParameterCombination", "ValidationException":
		return AWSErrorInfo{
			Category:    AWSErrorInvalidInput,
			ErrorCode:   errorCode,
			Message:     message,
			IsRetryable: false,
		}

	// Temporary/transient errors (retry)
	case "InternalError", "ServiceUnavailable", "InternalFailure", "Unavailable":
		return AWSErrorInfo{
			Category:    AWSErrorTemporary,
			ErrorCode:   errorCode,
			Message:     message,
			IsRetryable: true,
		}

	default:
		// Check for rate limiting patterns in error message
		if strings.Contains(strings.ToLower(message), "rate limit") ||
			strings.Contains(strings.ToLower(message), "throttl") ||
			strings.Contains(strings.ToLower(message), "too many requests") {
			return AWSErrorInfo{
				Category:    AWSErrorRateLimit,
				ErrorCode:   errorCode,
				Message:     message,
				IsRetryable: true,
			}
		}

		// Default to unknown
		return AWSErrorInfo{
			Category:    AWSErrorUnknown,
			ErrorCode:   errorCode,
			Message:     message,
			IsRetryable: false, // Conservative default
		}
	}
}

// RateLimitConfig configures rate limiting for AWS API calls
type RateLimitConfig struct {
	// QPS is the maximum queries per second
	QPS float64
	// Burst is the maximum burst size
	Burst int
}

// DefaultRateLimitConfig returns sensible defaults for AWS API rate limiting
// EC2 has different limits per API, but 10 QPS with burst 20 is conservative
func DefaultRateLimitConfig() RateLimitConfig {
	return RateLimitConfig{
		QPS:   10,
		Burst: 20,
	}
}

func newRateLimiter(qps float64, burst int) (*rate.Limiter, error) {
	if qps <= 0 {
		return nil, fmt.Errorf("rate limiter qps must be positive: %f", qps)
	}
	if burst < 1 {
		return nil, fmt.Errorf("rate limiter burst must be at least 1: %d", burst)
	}

	return rate.NewLimiter(rate.Limit(qps), burst), nil
}

type defaultClient struct {
	ec2Client   EC2API
	rateLimiter *rate.Limiter
	// vpcID, when non-empty, scopes all DescribeNetworkInterfaces calls to a
	// single VPC. Private IPs are not unique across VPCs in a region, so
	// without this an IP lookup can match an ENI in an unrelated VPC.
	vpcID string
}

// ClientOption customizes client construction
type ClientOption func(*defaultClient)

// WithVPCID scopes ENI lookups to the given VPC ID
func WithVPCID(vpcID string) ClientOption {
	return func(c *defaultClient) {
		c.vpcID = vpcID
	}
}

const (
	awsAPIMaxAttempts  = 3
	awsAPIBaseBackoff  = 100 * time.Millisecond
	awsAPIMaxBackoff   = 2 * time.Second
	awsAPIDelayDivisor = 2 // delay range is [backoff/2, backoff]
)

// NewClient creates a new AWS client with default rate limiting
func NewClient(ctx context.Context) (Client, error) {
	return NewClientWithRateLimiter(ctx, DefaultRateLimitConfig())
}

// NewClientWithRateLimiter creates a new AWS client with custom rate limiting
func NewClientWithRateLimiter(ctx context.Context, rlConfig RateLimitConfig, opts ...ClientOption) (Client, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to load SDK config: %w", err)
	}

	// Set custom User-Agent
	cfg.AppID = "k8s-eni-tagger"

	limiter, err := newRateLimiter(rlConfig.QPS, rlConfig.Burst)
	if err != nil {
		return nil, err
	}

	// Support custom AWS endpoint for testing/mocking
	// Check AWS_ENDPOINT_URL environment variable
	ec2Options := []func(*ec2.Options){}
	// We implement our own retry loop that re-enters the rate limiter on each attempt.
	// To avoid multiplicative retries (SDK retries inside our manual retries), disable SDK retries here.
	ec2Options = append(ec2Options, func(o *ec2.Options) {
		o.Retryer = retry.NewStandard(func(so *retry.StandardOptions) {
			so.MaxAttempts = 1
		})
	})
	if endpoint := os.Getenv("AWS_ENDPOINT_URL"); endpoint != "" {
		ec2Options = append(ec2Options, func(o *ec2.Options) {
			o.BaseEndpoint = aws.String(endpoint)
		})
	}

	c := &defaultClient{
		ec2Client:   ec2.NewFromConfig(cfg, ec2Options...),
		rateLimiter: limiter,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// GetEC2Client returns the underlying EC2 client for sharing with other components
// Note: This now returns an interface, callers may need to type assert if they need the specific struct
// but for general usage the interface should suffice if extended.
// However, since we return *ec2.Client in the interface, we might have to cast it or change the interface return type.
// To avoid breaking changes, we'll keep the signature but cast if possible, or better yet,
// since we know in production it's *ec2.Client, we can type assert.
func (c *defaultClient) GetEC2Client() *ec2.Client {
	if client, ok := c.ec2Client.(*ec2.Client); ok {
		return client
	}
	return nil
}

// GetENIInfoByIP finds the ENI details associated with a private IP address
func (c *defaultClient) GetENIInfoByIP(ctx context.Context, ip string) (*ENIInfo, error) {
	start := time.Now()
	status := "success"
	defer func() {
		duration := time.Since(start).Seconds()
		metrics.AWSAPILatency.WithLabelValues("DescribeNetworkInterfaces", status).Observe(duration)
	}()

	input := &ec2.DescribeNetworkInterfacesInput{
		Filters: c.ipFilters([]string{ip}),
	}

	var result *ec2.DescribeNetworkInterfacesOutput
	err := c.doWithRetry(ctx, "DescribeNetworkInterfaces", awsAPIMaxAttempts, func(ctx context.Context) error {
		if err := c.rateLimiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter wait: %w", err)
		}
		var callErr error
		result, callErr = c.ec2Client.DescribeNetworkInterfaces(ctx, input)
		return callErr
	})
	if err != nil {
		status = "error"
		awsErr := categorizeAWSError(err)
		switch awsErr.Category {
		case AWSErrorPermission:
			return nil, fmt.Errorf("insufficient permissions to describe network interfaces (check ec2:DescribeNetworkInterfaces): %w", err)
		case AWSErrorRateLimit:
			return nil, fmt.Errorf("aws throttling while describing network interfaces: %w", err)
		case AWSErrorTemporary:
			return nil, fmt.Errorf("temporary aws error while describing network interfaces: %w", err)
		default:
			return nil, fmt.Errorf("failed to describe network interfaces: %w", err)
		}
	}

	if len(result.NetworkInterfaces) == 0 {
		return nil, fmt.Errorf("no ENI found for IP %s (pod may be using host network or Fargate)", ip)
	}

	// Private IPs are only unique within a VPC. Multiple matches mean the
	// lookup spans VPCs (or is otherwise ambiguous); tagging the wrong ENI is
	// worse than failing, so refuse instead of picking one.
	if len(result.NetworkInterfaces) > 1 {
		ids := make([]string, 0, len(result.NetworkInterfaces))
		for _, eni := range result.NetworkInterfaces {
			ids = append(ids, aws.ToString(eni.NetworkInterfaceId))
		}
		return nil, fmt.Errorf("multiple ENIs (%s) match IP %s; set --vpc-id to scope lookups to a single VPC", strings.Join(ids, ", "), ip)
	}

	return eniToInfo(result.NetworkInterfaces[0]), nil
}

// ipFilters builds DescribeNetworkInterfaces filters for the given private
// IPs, scoped to the configured VPC when set.
func (c *defaultClient) ipFilters(ips []string) []types.Filter {
	filters := []types.Filter{
		{
			Name:   aws.String("private-ip-address"),
			Values: ips,
		},
	}
	if c.vpcID != "" {
		filters = append(filters, types.Filter{
			Name:   aws.String("vpc-id"),
			Values: []string{c.vpcID},
		})
	}
	return filters
}

// eniToInfo converts an EC2 network interface into an ENIInfo, including the
// shared-ENI heuristics.
func eniToInfo(eni types.NetworkInterface) *ENIInfo {
	tags := make(map[string]string)
	for _, t := range eni.TagSet {
		if t.Key != nil && t.Value != nil {
			tags[*t.Key] = *t.Value
		}
	}

	info := &ENIInfo{
		ID:            aws.ToString(eni.NetworkInterfaceId),
		SubnetID:      aws.ToString(eni.SubnetId),
		InterfaceType: string(eni.InterfaceType),
		Description:   aws.ToString(eni.Description),
		Tags:          tags,
	}

	// Determine if ENI is shared using improved heuristics
	// Check description for AWS VPC CNI patterns
	isVPCCNI := strings.Contains(aws.ToString(eni.Description), "aws-K8S-")

	switch {
	case string(eni.InterfaceType) == "branch":
		// EKS Fargate/trunk-based - branch ENIs are pod-exclusive
		info.IsShared = false
	case string(eni.InterfaceType) == "trunk":
		// Trunk ENIs host multiple branch ENIs
		info.IsShared = true
	case isVPCCNI && len(eni.PrivateIpAddresses) == 1:
		// VPC CNI secondary ENI with single IP - likely pod exclusive (prefix delegation)
		info.IsShared = false
	case len(eni.PrivateIpAddresses) > 1:
		// Multiple IPs on same ENI - definitely shared
		info.IsShared = true
	default:
		// Single IP, standard interface - could be either, assume not shared
		info.IsShared = false
	}

	return info
}

// describeIPBatchSize is the maximum number of filter values accepted per
// DescribeNetworkInterfaces call.
const describeIPBatchSize = 200

// GetENIInfosByIPs resolves many private IPs to ENIs in batches of up to 200
// IPs per DescribeNetworkInterfaces call. It is used for cold-start cache
// warmup: 5000 pods resolve in ~25 API calls instead of 5000.
//
// The result maps each found IP to its ENI. IPs with no match are simply
// absent (callers fall back to per-IP lookup); IPs matched by more than one
// ENI are also omitted so the per-IP path can surface the ambiguity error.
func (c *defaultClient) GetENIInfosByIPs(ctx context.Context, ips []string) (map[string]*ENIInfo, error) {
	result := make(map[string]*ENIInfo, len(ips))
	ambiguous := make(map[string]bool)

	for start := 0; start < len(ips); start += describeIPBatchSize {
		end := start + describeIPBatchSize
		if end > len(ips) {
			end = len(ips)
		}
		batch := ips[start:end]
		requested := make(map[string]bool, len(batch))
		for _, ip := range batch {
			requested[ip] = true
		}

		input := &ec2.DescribeNetworkInterfacesInput{
			Filters: c.ipFilters(batch),
		}

		for {
			apiStart := time.Now()
			status := "success"

			var page *ec2.DescribeNetworkInterfacesOutput
			err := c.doWithRetry(ctx, "DescribeNetworkInterfaces", awsAPIMaxAttempts, func(ctx context.Context) error {
				if err := c.rateLimiter.Wait(ctx); err != nil {
					return fmt.Errorf("rate limiter wait: %w", err)
				}
				var callErr error
				page, callErr = c.ec2Client.DescribeNetworkInterfaces(ctx, input)
				return callErr
			})
			if err != nil {
				status = "error"
			}
			metrics.AWSAPILatency.WithLabelValues("DescribeNetworkInterfaces", status).Observe(time.Since(apiStart).Seconds())
			if err != nil {
				return nil, fmt.Errorf("failed to describe network interfaces batch: %w", err)
			}

			for _, eni := range page.NetworkInterfaces {
				info := eniToInfo(eni)
				for _, addr := range eni.PrivateIpAddresses {
					ip := aws.ToString(addr.PrivateIpAddress)
					if !requested[ip] || ambiguous[ip] {
						continue
					}
					if existing, ok := result[ip]; ok && existing.ID != info.ID {
						ambiguous[ip] = true
						delete(result, ip)
						continue
					}
					result[ip] = info
				}
			}

			if page.NextToken == nil {
				break
			}
			input.NextToken = page.NextToken
		}
	}

	return result, nil
}

// TagENI adds tags to an ENI
func (c *defaultClient) TagENI(ctx context.Context, eniID string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}

	start := time.Now()
	status := "success"
	defer func() {
		duration := time.Since(start).Seconds()
		metrics.AWSAPILatency.WithLabelValues("CreateTags", status).Observe(duration)
	}()

	var ec2Tags []types.Tag
	for k, v := range tags {
		ec2Tags = append(ec2Tags, types.Tag{
			Key:   aws.String(k),
			Value: aws.String(v),
		})
	}

	input := &ec2.CreateTagsInput{
		Resources: []string{eniID},
		Tags:      ec2Tags,
	}

	err := c.doWithRetry(ctx, "CreateTags", awsAPIMaxAttempts, func(ctx context.Context) error {
		if err := c.rateLimiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter wait: %w", err)
		}
		_, callErr := c.ec2Client.CreateTags(ctx, input)
		return callErr
	})
	if err != nil {
		status = "error"
		awsErr := categorizeAWSError(err)
		switch awsErr.Category {
		case AWSErrorNotFound:
			return fmt.Errorf("ENI %s not found (may have been deleted): %w", eniID, err)
		case AWSErrorPermission:
			return fmt.Errorf("insufficient permissions to tag ENI %s (check ec2:CreateTags): %w", eniID, err)
		case AWSErrorInvalidInput:
			return fmt.Errorf("invalid tag request for ENI %s: %w", eniID, err)
		default:
			return fmt.Errorf("failed to tag ENI %s: %w", eniID, err)
		}
	}

	return nil
}

// UntagENI removes tags from an ENI
func (c *defaultClient) UntagENI(ctx context.Context, eniID string, tagKeys []string) error {
	if len(tagKeys) == 0 {
		return nil
	}

	start := time.Now()
	status := "success"
	defer func() {
		duration := time.Since(start).Seconds()
		metrics.AWSAPILatency.WithLabelValues("DeleteTags", status).Observe(duration)
	}()

	var ec2Tags []types.Tag
	for _, k := range tagKeys {
		ec2Tags = append(ec2Tags, types.Tag{
			Key: aws.String(k),
		})
	}

	input := &ec2.DeleteTagsInput{
		Resources: []string{eniID},
		Tags:      ec2Tags,
	}

	err := c.doWithRetry(ctx, "DeleteTags", awsAPIMaxAttempts, func(ctx context.Context) error {
		if err := c.rateLimiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter wait: %w", err)
		}
		_, callErr := c.ec2Client.DeleteTags(ctx, input)
		return callErr
	})
	if err != nil {
		status = "error"
		awsErr := categorizeAWSError(err)
		switch awsErr.Category {
		case AWSErrorNotFound:
			return fmt.Errorf("ENI %s not found (may have been deleted): %w", eniID, err)
		case AWSErrorPermission:
			return fmt.Errorf("insufficient permissions to untag ENI %s (check ec2:DeleteTags): %w", eniID, err)
		case AWSErrorInvalidInput:
			return fmt.Errorf("invalid untag request for ENI %s: %w", eniID, err)
		default:
			return fmt.Errorf("failed to untag ENI %s: %w", eniID, err)
		}
	}

	return nil
}

func (c *defaultClient) doWithRetry(ctx context.Context, op string, maxAttempts int, call func(context.Context) error) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		callErr := call(ctx)
		if callErr == nil {
			return nil
		}
		lastErr = callErr
		awsErr := categorizeAWSError(callErr)
		if !awsErr.IsRetryable || attempt == maxAttempts-1 {
			return callErr
		}
		// Exponential backoff with jitter, capped (jitter up to 50% of backoff)
		backoff := awsAPIBaseBackoff << attempt
		if backoff > awsAPIMaxBackoff {
			backoff = awsAPIMaxBackoff
		}
		half := backoff / awsAPIDelayDivisor
		jitter := rand.N(half)
		delay := backoff/2 + jitter
		log.Printf("[AWSClient] retrying %s (attempt %d/%d): category=%v code=%s delay=%s err=%v", op, attempt+2, maxAttempts, awsErr.Category, awsErr.ErrorCode, delay, callErr)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return lastErr
}

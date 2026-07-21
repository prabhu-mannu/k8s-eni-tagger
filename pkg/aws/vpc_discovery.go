package aws

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
)

// vpcDiscoveryTimeout bounds the whole IMDS conversation so startup on
// non-EC2 environments (where the metadata endpoint is unreachable) fails
// fast instead of hanging.
const vpcDiscoveryTimeout = 10 * time.Second

// DiscoverVPCID queries EC2 instance metadata (IMDS) for the VPC of the
// instance's primary network interface. It returns an error off EC2 (or when
// IMDS is disabled via AWS_EC2_METADATA_DISABLED), in which case callers
// should fall back to running without VPC scoping.
func DiscoverVPCID(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, vpcDiscoveryTimeout)
	defer cancel()

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("unable to load SDK config for IMDS: %w", err)
	}
	client := imds.NewFromConfig(cfg)

	mac, err := getIMDSValue(ctx, client, "mac")
	if err != nil {
		return "", fmt.Errorf("failed to read instance MAC from IMDS: %w", err)
	}

	vpcID, err := getIMDSValue(ctx, client, "network/interfaces/macs/"+mac+"/vpc-id")
	if err != nil {
		return "", fmt.Errorf("failed to read VPC ID from IMDS: %w", err)
	}
	if !strings.HasPrefix(vpcID, "vpc-") {
		return "", fmt.Errorf("IMDS returned unexpected VPC ID %q", vpcID)
	}
	return vpcID, nil
}

func getIMDSValue(ctx context.Context, client *imds.Client, path string) (string, error) {
	out, err := client.GetMetadata(ctx, &imds.GetMetadataInput{Path: path})
	if err != nil {
		return "", err
	}
	defer out.Content.Close()
	data, err := io.ReadAll(out.Content)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

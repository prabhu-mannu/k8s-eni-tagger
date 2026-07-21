package cache

import (
	"context"
	"testing"

	"k8s-eni-tagger/pkg/aws"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

// MockAWSClient implements aws.Client for testing
type MockAWSClient struct {
	GetENIInfoByIPFunc func(ctx context.Context, ip string) (*aws.ENIInfo, error)
}

func (m *MockAWSClient) GetENIInfoByIP(ctx context.Context, ip string) (*aws.ENIInfo, error) {
	return m.GetENIInfoByIPFunc(ctx, ip)
}
func (m *MockAWSClient) GetENIInfosByIPs(ctx context.Context, ips []string) (map[string]*aws.ENIInfo, error) {
	return nil, nil
}
func (m *MockAWSClient) TagENI(ctx context.Context, eniID string, tags map[string]string) error {
	return nil
}
func (m *MockAWSClient) UntagENI(ctx context.Context, eniID string, tagKeys []string) error {
	return nil
}
func (m *MockAWSClient) GetEC2Client() *ec2.Client { return nil } // simplified

func TestENICache_HitAndUIDMismatch(t *testing.T) {
	awsCalls := 0
	mockAWS := &MockAWSClient{
		GetENIInfoByIPFunc: func(ctx context.Context, ip string) (*aws.ENIInfo, error) {
			awsCalls++
			return &aws.ENIInfo{ID: "eni-new"}, nil
		},
	}
	c := NewENICache(mockAWS)
	c.set("10.0.0.1", &aws.ENIInfo{ID: "eni-1", SubnetID: "subnet-1"}, "pod-1")

	// Valid lookup (correct UID) hits cache
	info, err := c.GetENIInfoByIP(context.Background(), "10.0.0.1", "pod-1")
	if err != nil {
		t.Errorf("GetENIInfoByIP failed: %v", err)
	}
	if info.ID != "eni-1" {
		t.Errorf("Expected eni-1, got %s", info.ID)
	}
	if awsCalls != 0 {
		t.Errorf("Expected no AWS calls on cache hit, got %d", awsCalls)
	}

	// Wrong UID -> miss, refreshed from AWS
	infoMiss, errMiss := c.GetENIInfoByIP(context.Background(), "10.0.0.1", "pod-other")
	if errMiss != nil {
		t.Errorf("GetENIInfoByIP (miss) failed: %v", errMiss)
	}
	if infoMiss.ID != "eni-new" {
		t.Errorf("Expected eni-new on UID mismatch, got %s", infoMiss.ID)
	}
	if awsCalls != 1 {
		t.Errorf("Expected 1 AWS call on UID mismatch, got %d", awsCalls)
	}
}

func TestENICache_Size(t *testing.T) {
	c := NewENICache(&MockAWSClient{})

	// Initially 0
	if c.Size() != 0 {
		t.Errorf("Expected size 0, got %d", c.Size())
	}

	// Add mock entry
	c.set("1.1.1.1", &aws.ENIInfo{}, "pod-1")
	if c.Size() != 1 {
		t.Errorf("Expected size 1, got %d", c.Size())
	}
}

func TestENICache_InvalidateUIDMismatchDoesNotDelete(t *testing.T) {
	mockAWS := &MockAWSClient{
		GetENIInfoByIPFunc: func(ctx context.Context, ip string) (*aws.ENIInfo, error) {
			return &aws.ENIInfo{ID: "eni-3"}, nil
		},
	}
	c := NewENICache(mockAWS)

	_, err := c.GetENIInfoByIP(context.Background(), "10.0.0.3", "pod-a")
	if err != nil {
		t.Fatalf("GetENIInfoByIP failed: %v", err)
	}

	c.Invalidate(context.Background(), "10.0.0.3", "pod-b")
	if c.Size() != 1 {
		t.Fatalf("Expected cache entry to remain after UID mismatch, got size %d", c.Size())
	}

	c.Invalidate(context.Background(), "10.0.0.3", "pod-a")
	if c.Size() != 0 {
		t.Fatalf("Expected cache entry removed on matching UID, got size %d", c.Size())
	}
}

func TestENICache_SeedDoesNotOverwrite(t *testing.T) {
	c := NewENICache(&MockAWSClient{})

	c.Seed("10.0.0.5", "pod-5", &aws.ENIInfo{ID: "eni-seeded"})
	info, ok := c.get(context.Background(), "10.0.0.5", "pod-5")
	if !ok || info.ID != "eni-seeded" {
		t.Fatalf("Expected seeded entry eni-seeded, got %v (ok=%v)", info, ok)
	}

	// Seeding again for the same IP must not replace the existing entry
	c.Seed("10.0.0.5", "pod-other", &aws.ENIInfo{ID: "eni-late"})
	info, ok = c.get(context.Background(), "10.0.0.5", "pod-5")
	if !ok || info.ID != "eni-seeded" {
		t.Fatalf("Expected original entry to survive re-seed, got %v (ok=%v)", info, ok)
	}
}

func TestENICache_UpdateTags(t *testing.T) {
	c := NewENICache(&MockAWSClient{})

	original := &aws.ENIInfo{
		ID:   "eni-1",
		Tags: map[string]string{"keep": "1", "remove-me": "x"},
	}
	c.set("10.0.0.7", original, "pod-7")

	// UID mismatch: no change
	c.UpdateTags("10.0.0.7", "pod-other", map[string]string{"new": "v"}, nil)
	info, _ := c.get(context.Background(), "10.0.0.7", "pod-7")
	if _, ok := info.Tags["new"]; ok {
		t.Fatal("Expected no tag update on UID mismatch")
	}

	// Matching UID: delta applied copy-on-write
	c.UpdateTags("10.0.0.7", "pod-7", map[string]string{"new": "v", "keep": "2"}, []string{"remove-me"})
	info, _ = c.get(context.Background(), "10.0.0.7", "pod-7")
	if info.Tags["new"] != "v" || info.Tags["keep"] != "2" {
		t.Errorf("Expected added/updated tags, got %v", info.Tags)
	}
	if _, ok := info.Tags["remove-me"]; ok {
		t.Errorf("Expected remove-me deleted, got %v", info.Tags)
	}

	// Copy-on-write: the originally stored Info must be untouched
	if original.Tags["keep"] != "1" {
		t.Errorf("Expected original ENIInfo unchanged, got %v", original.Tags)
	}

	// Unknown IP: no panic
	c.UpdateTags("10.9.9.9", "pod-7", map[string]string{"a": "b"}, nil)
}

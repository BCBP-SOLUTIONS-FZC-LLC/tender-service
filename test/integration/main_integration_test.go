//go:build integration

// Package integration tests the adapters against real peers in containers:
// object storage on MinIO and the cache on Valkey.
package integration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	documentBucket = "documents"
	intakeBucket   = "intake"
	artifactBucket = "artifacts"
)

var (
	s3Client   *s3.Client
	valkeyAddr string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372", Cmd: []string{"server", "/data"}, ExposedPorts: []string{"9000/tcp"},
			Env:        map[string]string{"MINIO_ROOT_USER": "minioadmin", "MINIO_ROOT_PASSWORD": "minioadmin"},
			WaitingFor: wait.ForHTTP("/minio/health/ready").WithPort("9000/tcp").WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "minio:", err)
		return 1
	}
	defer func() { _ = c.Terminate(ctx) }()
	endpoint, err := c.PortEndpoint(ctx, "9000/tcp", "http")
	if err != nil {
		fmt.Fprintln(os.Stderr, "minio endpoint:", err)
		return 1
	}
	s3Client = s3.New(s3.Options{
		Region: "ap-south-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("minioadmin", "minioadmin", ""),
		// MinIO reports ready before its object layer is initialised and answers 503 until it is.
		Retryer: retry.AddWithErrorCodes(retry.AddWithMaxAttempts(retry.NewStandard(), 10), "XMinioServerNotInitialized"),
	})
	for _, b := range []string{documentBucket, intakeBucket} {
		if _, err := s3Client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b)}); err != nil {
			fmt.Fprintln(os.Stderr, "bucket:", err)
			return 1
		}
	}
	if _, err := s3Client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(artifactBucket), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		fmt.Fprintln(os.Stderr, "artifact bucket:", err)
		return 1
	}
	_, err = s3Client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String(documentBucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "versioning:", err)
		return 1
	}
	v, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "valkey/valkey:8.1.12-alpine@sha256:c3b7a10e8080c9de0c61791a78c791b293fa440e791d7b67bcd2be968f3446a7", ExposedPorts: []string{"6379/tcp"},
			WaitingFor: wait.ForLog("Ready to accept connections").WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "valkey:", err)
		return 1
	}
	defer func() { _ = v.Terminate(ctx) }()
	if valkeyAddr, err = v.PortEndpoint(ctx, "6379/tcp", ""); err != nil {
		fmt.Fprintln(os.Stderr, "valkey endpoint:", err)
		return 1
	}
	return m.Run()
}

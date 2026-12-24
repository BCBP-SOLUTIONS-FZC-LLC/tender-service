// Command scanstub is the Document Scan Service stub of the blackbox and end-to-end stacks (document scan contract §9).
// It reads the named object version, chooses its verdict from the content, publishes DocumentScanCompleted and answers
// the status read. PUT /control/unavailable with {"unavailable":true} makes both scan routes answer 503. It runs in
// local and test environments only, keeps its scans in memory, and is in no image of the service. `scanstub
// -healthcheck` asks a running one on SCAN_LISTEN's port for /healthz and exits 0 or 1, for a container with no shell.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
)

func main() {
	health := flag.Bool("healthcheck", false, "ask the running scanstub for /healthz and exit")
	flag.Parse()
	listen := os.Getenv("SCAN_LISTEN")
	if *health {
		os.Exit(healthcheck(listen))
	}
	if err := serve(listen, os.Getenv("SCAN_TOPIC_ARN"), os.Getenv("AWS_REGION")); err != nil {
		fmt.Fprintln(os.Stderr, "scanstub:", err)
		os.Exit(1)
	}
}

func serve(listen, topic, region string) error {
	if listen == "" || topic == "" || region == "" {
		return errors.New("SCAN_LISTEN, SCAN_TOPIC_ARN and AWS_REGION are required")
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(region))
	if err != nil {
		return fmt.Errorf("aws config: %w", err)
	}
	publisher, err := events.NewSNSPublisher(events.SNSConfig{TopicARN: topic, Region: region, Logger: stderrLog{}})
	if err != nil {
		return fmt.Errorf("publisher: %w", err)
	}
	// Path-style addressing is what the local object store serves.
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = true })
	st := newStub(s3Reader(client), publisher, time.Now, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "scanstub: "+format+"\n", args...)
	})
	server := &http.Server{Addr: listen, Handler: st.handler(), ReadHeaderTimeout: 10 * time.Second}
	fmt.Fprintln(os.Stderr, "scanstub: listening on", listen)
	return server.ListenAndServe()
}

func s3Reader(client *s3.Client) readObject {
	return func(ctx context.Context, bucket, key, version string) (io.ReadCloser, error) {
		out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(version)})
		var noKey *types.NoSuchKey
		var api smithy.APIError
		if errors.As(err, &noKey) || (errors.As(err, &api) && api.ErrorCode() == "NoSuchVersion") {
			return nil, errNoSuchObject
		}
		if err != nil {
			return nil, err
		}
		return out.Body, nil
	}
}

type stderrLog struct{}

func (stderrLog) Debug(string, map[string]any) {}

func (stderrLog) Info(string, map[string]any) {}

func (stderrLog) Warn(msg string, f map[string]any) { fmt.Fprintln(os.Stderr, "scanstub:", msg, f) }

func (stderrLog) Error(msg string, f map[string]any) { fmt.Fprintln(os.Stderr, "scanstub:", msg, f) }

func healthcheck(listen string) int {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
	if err != nil {
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return 1
	}
	return 0
}

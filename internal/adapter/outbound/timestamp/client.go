// Package timestamp is the client of the RFC 3161 timestamp service (LLD §16.17).
package timestamp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"math/big"
	"net/http"
	"time"

	"github.com/digitorus/pkcs7"
	tsp "github.com/digitorus/timestamp"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.Timestamps = (*Client)(nil)

type Client struct {
	peer    *peer.Client
	roots   *x509.CertPool
	timeout time.Duration
}

func New(p *peer.Client, roots *x509.CertPool, timeout time.Duration) *Client {
	return &Client{peer: p, roots: roots, timeout: timeout}
}

// Stamp obtains a timestamp token over the SHA-256 of the signature value and returns the token and its time.
func (c *Client) Stamp(ctx context.Context, signature []byte) ([]byte, time.Time, error) {
	digest := sha256.Sum256(signature)
	nonce, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return nil, time.Time{}, unavailable(err)
	}
	query, err := (&tsp.Request{HashAlgorithm: crypto.SHA256, HashedMessage: digest[:], Certificates: true, Nonce: nonce}).Marshal()
	if err != nil {
		return nil, time.Time{}, unavailable(err)
	}
	var reply []byte
	err = c.peer.Do(ctx, peer.Call{
		Method: http.MethodPost, Caller: peer.Workload, Timeout: c.timeout, Retries: 1,
		Body: peer.Raw{Type: "application/timestamp-query", Data: query}, Response: &reply,
	})
	if err != nil {
		return nil, time.Time{}, unavailable(err)
	}
	ts, err := tsp.ParseResponse(reply)
	if err != nil {
		return nil, time.Time{}, unavailable(err)
	}
	switch {
	case ts.HashAlgorithm != crypto.SHA256 || !bytes.Equal(ts.HashedMessage, digest[:]):
		return nil, time.Time{}, unavailable(errors.New("timestamp imprint differs from the request"))
	case ts.Nonce == nil || ts.Nonce.Cmp(nonce) != 0:
		return nil, time.Time{}, unavailable(errors.New("timestamp nonce differs from the request"))
	}
	p7, err := pkcs7.Parse(ts.RawToken)
	if err == nil {
		err = p7.VerifyWithOpts(x509.VerifyOptions{
			Roots: c.roots, CurrentTime: ts.Time, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
		})
	}
	if err != nil {
		return nil, time.Time{}, unavailable(err)
	}
	return ts.RawToken, ts.Time, nil
}

func unavailable(err error) error {
	return errcode.Wrap(errcode.TimestampUnavailable, "", err)
}

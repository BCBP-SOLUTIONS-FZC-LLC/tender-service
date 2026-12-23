// Package userprofile is the client of IAM's User Profile service (LLD §16.5).
package userprofile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.Signatures = (*Client)(nil)

type Client struct {
	profile   *peer.Client
	images    *peer.Client
	imageHost string
	timeout   time.Duration
	fetch     time.Duration
}

// New takes the User Profile peer, a peer whose base is https://<imageHost> for the presigned image links, and the
// timeouts of the two calls.
func New(profile, images *peer.Client, imageHost string, timeout, fetch time.Duration) *Client {
	return &Client{profile: profile, images: images, imageHost: imageHost, timeout: timeout, fetch: fetch}
}

// Signature reads the signature reference with the system-caller headers and fetches the image from an https link on
// the object-storage host only. Errors never carry the link (§12.11 rule 9, §16.5).
func (c *Client) Signature(ctx context.Context, tenantID, userID uuid.UUID) ([]byte, string, error) {
	var ref struct {
		SignatureURL       string `json:"signature_url"`
		SignatureImageHash string `json:"signature_image_hash"`
	}
	err := c.profile.Do(ctx, peer.Call{
		Operation: "signature", Method: http.MethodGet, Path: "/api/v1/internal/users/" + userID.String() + "/signature", Tenant: tenantID, Caller: peer.System,
		Timeout: c.timeout, Retries: 1, Response: &ref,
	})
	if err != nil {
		return nil, "", c.profileFailure(err)
	}
	u, err := url.Parse(ref.SignatureURL)
	if err != nil || u.Scheme != "https" || u.Host != c.imageHost {
		return nil, "", errcode.New(errcode.SignatureIntegrityFailed, "the signature link is not on the object-storage host")
	}
	var image []byte
	err = c.images.Do(ctx, peer.Call{Operation: "signature_image", Method: http.MethodGet, Path: u.RequestURI(), Caller: peer.Workload, Timeout: c.fetch, Retries: 1,
		Response: &image})
	if err != nil {
		return nil, "", errcode.Wrap(errcode.UserProfileUnavailable, "", errors.New("signature image fetch failed"))
	}
	sum := sha256.Sum256(image)
	hash := hex.EncodeToString(sum[:])
	if !strings.EqualFold(hash, ref.SignatureImageHash) {
		return nil, "", errcode.New(errcode.SignatureIntegrityFailed, "the signature image differs from its recorded hash")
	}
	return image, hash, nil
}

func (c *Client) profileFailure(err error) error {
	var se *peer.StatusError
	switch {
	case errors.As(err, &se) && se.Status == http.StatusNotFound && se.Code == "USER_NOT_FOUND":
		return errcode.New(errcode.SignatureMissing, "the approver has no user profile")
	case errors.As(err, &se) && se.Status == http.StatusNotFound:
		return errcode.New(errcode.SignatureMissing, "the approver has no signature on their profile")
	case errors.As(err, &se) && se.Status == http.StatusForbidden:
		return errcode.Wrap(errcode.InternalError, "the service's rights at User Profile are wrong", err)
	case errors.As(err, &se):
		return c.profile.Unmapped(se)
	}
	return errcode.Wrap(errcode.UserProfileUnavailable, "", err)
}

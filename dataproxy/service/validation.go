package service

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/flyteorg/flyte/v2/dataproxy/config"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/dataproxy"
)

// validateUploadRequest performs validation on the upload request.
func validateUploadRequest(ctx context.Context, req *dataproxy.CreateUploadLocationRequest, cfg config.DataProxyConfig) error {
	if len(req.FilenameRoot) == 0 && len(req.ContentMd5) == 0 {
		return fmt.Errorf("either filename_root or content_md5 must be provided")
	}

	if err := validateExpiresIn(req.ExpiresIn, cfg.Upload.MaxExpiresIn.Duration); err != nil {
		return err
	}

	// Validate content_length against platform maximum
	if req.ContentLength > 0 {
		maxSize := cfg.Upload.MaxSize.Value()
		if maxSize > 0 && req.ContentLength > maxSize {
			return fmt.Errorf("content_length (%d bytes) exceeds maximum allowed size of %d bytes",
				req.ContentLength, maxSize)
		}
	}

	return nil
}

// validateDownloadRequest checks expires_in for download links.
func validateDownloadRequest(req *dataproxy.CreateDownloadLinkRequest, cfg config.DataProxyConfig) error {
	return validateExpiresIn(req.ExpiresIn, cfg.Download.MaxExpiresIn.Duration)
}

// validateExpiresIn rejects a set expires_in that is malformed, not positive, or above maxExpiration
// (when a maximum is configured). An unset expires_in is allowed; callers default it.
func validateExpiresIn(expiresIn *durationpb.Duration, maxExpiration time.Duration) error {
	if expiresIn == nil {
		return nil
	}
	if !expiresIn.IsValid() {
		return fmt.Errorf("expires_in (%v) is invalid", expiresIn)
	}
	d := expiresIn.AsDuration()
	if d <= 0 {
		return fmt.Errorf("expires_in (%v) must be positive", d)
	}
	if maxExpiration > 0 && d > maxExpiration {
		return fmt.Errorf("expires_in (%v) exceeds maximum allowed duration of %v", d, maxExpiration)
	}
	return nil
}

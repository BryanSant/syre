package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gcpauth"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/sigv4"
)

// openBlobStore opens the hub's blob store from hub.toml [blobs] (docs/design/blobs.md):
// the disk in dir, or an S3-compatible or Cloud Storage bucket whose credentials are
// sealed in hub.toml (opened with box) or in the hub's environment (getenv). It makes no
// request to a bucket: checkBlobStore does, in the background.
func openBlobStore(cfg config.BlobsConfig, dir string, box *secrets.Box, getenv func(string) string) (blob.Store, error) {
	switch cfg.Kind() {
	case config.BlobBackendDisk:
		return blob.NewDisk(dir, cfg.MaxBytes())
	case config.BlobBackendS3:
		cred := sigv4.Credentials{AccessKeyID: strings.TrimSpace(cfg.AccessKeyID)}
		if cred.AccessKeyID != "" {
			var err error
			if cred.SecretAccessKey, err = openBlobSecret(box, "secret_access_key", cfg.SecretAccessKey); err != nil {
				return nil, err
			}
			if cfg.SessionToken != "" {
				if cred.SessionToken, err = openBlobSecret(box, "session_token", cfg.SessionToken); err != nil {
					return nil, err
				}
			}
		} else {
			cred = sigv4.Credentials{AccessKeyID: getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: getenv("AWS_SECRET_ACCESS_KEY"),
				SessionToken: getenv("AWS_SESSION_TOKEN")}
			if cred.AccessKeyID == "" || cred.SecretAccessKey == "" {
				return nil, errors.New("blobs: the s3 backend needs access_key_id and a sealed secret_access_key in hub.toml, or $AWS_ACCESS_KEY_ID and $AWS_SECRET_ACCESS_KEY in the hub's environment")
			}
		}
		pathStyle := strings.TrimSpace(cfg.Endpoint) != ""
		if cfg.PathStyle != nil {
			pathStyle = *cfg.PathStyle
		}
		return blob.NewS3(blob.S3Config{Bucket: cfg.Bucket, Prefix: cfg.Prefix, Endpoint: cfg.Endpoint, Region: cfg.Region, PathStyle: pathStyle,
			Credentials: cred, MaxSize: cfg.MaxBytes()})
	case config.BlobBackendGCS:
		var raw []byte
		if cfg.ServiceAccount != "" {
			key, err := openBlobSecret(box, "service_account", cfg.ServiceAccount)
			if err != nil {
				return nil, err
			}
			raw = []byte(key)
		} else {
			path := getenv("GOOGLE_APPLICATION_CREDENTIALS")
			if path == "" {
				return nil, errors.New("blobs: the gcs backend needs a sealed service_account in hub.toml, or $GOOGLE_APPLICATION_CREDENTIALS in the hub's environment")
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("blobs: read the service account key $GOOGLE_APPLICATION_CREDENTIALS names: %w", err)
			}
			raw = b
		}
		key, err := gcpauth.ParseServiceAccount(raw)
		if err != nil {
			return nil, fmt.Errorf("blobs: %w", err)
		}
		return blob.NewGCS(blob.GCSConfig{Bucket: cfg.Bucket, Prefix: cfg.Prefix, Endpoint: cfg.Endpoint, ServiceAccount: key, MaxSize: cfg.MaxBytes()})
	}
	return nil, fmt.Errorf("blobs: backend %q is not disk, s3 or gcs", cfg.Backend)
}

// openBlobSecret opens a credential hub.toml holds sealed for the blob store (`syre blobs
// seal <key>`). A value that is not sealed is refused: a secret in plain text in hub.toml
// would sit in backups and editors' histories.
func openBlobSecret(box *secrets.Box, key, sealed string) (string, error) {
	if !secrets.IsSealed(sealed) {
		return "", fmt.Errorf("blobs.%s is not sealed: run `syre blobs seal %s`, paste the value it prints into hub.toml, or leave it out and set it in the hub's environment", key, key)
	}
	if box == nil {
		return "", fmt.Errorf("blobs.%s is sealed, but the hub has no secret key", key)
	}
	v, err := box.Open(secrets.BlobStore(key), sealed)
	if err != nil {
		return "", fmt.Errorf("blobs.%s: %w", key, err)
	}
	return v, nil
}

// checkBlobStore reads a bucket once at start and aborts the uploads a stopped hub left
// unfinished: a bucket the hub cannot reach, or credentials it refuses, are logged loudly
// at start rather than at the first artifact. The disk store needs neither.
func (h *Hub) checkBlobStore(ctx context.Context, st blob.Store) {
	o, ok := st.(*blob.Object)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := o.Check(ctx); err != nil {
		h.logger.Error("the blob store cannot be read: artifacts, images and mirrors will fail until it can", "store", o.Location(), "err", err)
		return
	}
	if n, err := o.Sweep(ctx); err != nil {
		h.logger.Warn("abort the blob store's unfinished uploads failed", "store", o.Location(), "err", err)
	} else if n > 0 {
		h.logger.Info("aborted unfinished blob uploads", "store", o.Location(), "uploads", n)
	}
	h.logger.Info("blob store ready", "store", o.Location())
}

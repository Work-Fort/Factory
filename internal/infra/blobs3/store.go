// SPDX-License-Identifier: Apache-2.0

// Package blobs3 keeps blobs and unfinished uploads in an S3-compatible object
// store, from which clients download blobs directly by signed links. It never
// writes to the disk.
package blobs3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/Work-Fort/Factory/internal/domain"
)

// maxCopy is the largest object that S3 copies in one request.
const maxCopy = 5 << 30

// Config says where the bucket is.
type Config struct {
	Endpoint       string // https://host[:port]
	PublicEndpoint string // for signed links, when clients reach it elsewhere
	Region         string
	Bucket         string
	Prefix         string
	AccessKeyID    string
	SecretKey      string
	PathStyle      bool
}

// Staging holds the uploads that are not Remote until they are complete.
type Staging interface {
	domain.UploadStaging
	// OpenVerified opens a complete upload whose content has the digest d.
	OpenVerified(ctx context.Context, u domain.Upload, d domain.Digest) (*os.File, error)
}

// Store implements the content ports on a bucket.
type Store struct {
	cfg     Config
	staging Staging
	client  *minio.Client
	signer  *minio.Client
}

var _ domain.RemoteContent = (*Store)(nil)

// New returns a Store. It doesn't connect yet. Without staging all uploads have
// to be Remote.
func New(cfg Config, staging Staging) (*Store, error) {
	if cfg.PublicEndpoint == "" {
		cfg.PublicEndpoint = cfg.Endpoint
	}
	client, err := connect(cfg, cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	signer, err := connect(cfg, cfg.PublicEndpoint)
	if err != nil {
		return nil, err
	}
	return &Store{cfg, staging, client, signer}, nil
}

func connect(cfg Config, endpoint string) (*minio.Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("object storage endpoint %q must be a URL without a path", endpoint)
	}
	lookup := minio.BucketLookupAuto
	if cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	return minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretKey, ""),
		Secure:       u.Scheme == "https",
		Region:       cfg.Region, // given, so that signing never asks the network
		BucketLookup: lookup,
	})
}

// The areas of the bucket.
const (
	blobs   = "blobs"
	uploads = "uploads"
)

func (s *Store) dir(area string, ns domain.NamespaceID, repo domain.ImageRepoID) (string, error) {
	if ns == "" || repo == "" {
		return "", fmt.Errorf("%w storage ID", domain.ErrInvalid) // or a prefix would match too much
	}
	return s.cfg.Prefix + area + "/" + string(ns) + "/" + string(repo) + "/", nil
}

func (s *Store) object(k domain.BlobKey) (string, error) {
	d, err := domain.ParseDigest(string(k.Digest))
	if err != nil {
		return "", err
	}
	dir, err := s.dir(blobs, k.NamespaceID, k.RepoID)
	return dir + d.Algorithm() + "/" + d.Hex(), err
}

// objectRE has the ends of the names of objects that aren't at the plain path.
var objectRE = regexp.MustCompile(`^\.(?:enc|plain)\.[a-f0-9-]{36}$`)

func (s *Store) remoteObject(k domain.RemoteKey) (string, error) {
	if k.Object != "" && !objectRE.MatchString(k.Object) {
		return "", fmt.Errorf("%w object name", domain.ErrInvalid)
	}
	name, err := s.object(k.BlobKey)
	return name + k.Object, err
}

// Commit implements domain.BlobCommitter. If the upload is gone because it was
// committed before, and the process ended before anyone knew, that is fine.
func (s *Store) Commit(ctx context.Context, u domain.Upload, key domain.BlobKey) error {
	name, err := s.object(key)
	if err != nil {
		return err
	}
	var from domain.UploadStaging = s
	if u.Remote {
		err = s.join(ctx, u, key.Digest, name)
	} else {
		if s.staging == nil {
			return fmt.Errorf("%w upload: there is no disk for it", domain.ErrInvalid)
		}
		from, err = s.staging, s.send(ctx, u, key.Digest, name)
	}
	if errors.Is(err, fs.ErrNotExist) {
		if info, statErr := s.client.StatObject(ctx, s.cfg.Bucket, name, minio.StatObjectOptions{}); statErr == nil && info.Size == u.Offset {
			return nil
		}
	}
	if err != nil {
		return err
	}
	return from.Discard(ctx, u)
}

// send stores an upload from the disk as the object name.
func (s *Store) send(ctx context.Context, u domain.Upload, d domain.Digest, name string) error {
	f, err := s.staging.OpenVerified(ctx, u, d)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.cfg.Bucket, name, f, u.Offset, minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("store blob: %w", err)
	}
	return nil
}

// singlePut is the size up to which an object goes in one request.
const singlePut = 16 << 20

// abortTimeout is how long to try to drop the parts of a cancelled object.
const abortTimeout = 10 * time.Second

// Put implements domain.RemoteContent.
func (s *Store) Put(ctx context.Context, key domain.RemoteKey, size int64, r io.Reader) error {
	name, err := s.remoteObject(key)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.cfg.Bucket, name, r, size, minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil && size >= singlePut {
		// With ctx at its end the client can't clean up after itself.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancel()
		if abort := s.client.RemoveIncompleteUpload(ctx, s.cfg.Bucket, name); abort != nil {
			err = errors.Join(err, fmt.Errorf("drop the parts that were sent: %w", abort))
		}
	}
	return err
}

// Get implements domain.RemoteContent.
func (s *Store) Get(ctx context.Context, key domain.RemoteKey) (io.ReadCloser, error) {
	name, err := s.remoteObject(key)
	if err != nil {
		return nil, err
	}
	o, err := s.client.GetObject(ctx, s.cfg.Bucket, name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	if _, err := o.Stat(); err != nil { // only this asks for it
		if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
			err = fmt.Errorf("the object is %w", domain.ErrNotFound)
		}
		return nil, errors.Join(err, o.Close())
	}
	return o, nil
}

// Copy implements domain.RemoteContent. The object store copies by itself.
func (s *Store) Copy(ctx context.Context, from domain.RemoteKey, to domain.BlobKey) error {
	source, err := s.remoteObject(from)
	if err != nil {
		return err
	}
	target, err := s.object(to)
	if err != nil {
		return err
	}
	info, err := s.client.StatObject(ctx, s.cfg.Bucket, source, minio.StatObjectOptions{})
	if err != nil {
		return err
	}
	dst, src := minio.CopyDestOptions{Bucket: s.cfg.Bucket, Object: target}, minio.CopySrcOptions{Bucket: s.cfg.Bucket, Object: source}
	if info.Size > maxCopy {
		_, err = s.client.ComposeObject(ctx, dst, src) // in parts
	} else {
		_, err = s.client.CopyObject(ctx, dst, src)
	}
	return err
}

// Read implements domain.RemoteContent.
func (s *Store) Read(ctx context.Context, key domain.RemoteKey, limit int64) (_ []byte, err error) {
	name, err := s.remoteObject(key)
	if err != nil {
		return nil, err
	}
	o, err := s.client.GetObject(ctx, s.cfg.Bucket, name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, o.Close()) }()
	body, err := io.ReadAll(io.LimitReader(o, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = domain.ErrTooLarge
	}
	return body, err
}

// Delete implements domain.RemoteContent.
func (s *Store) Delete(ctx context.Context, key domain.RemoteKey) error {
	name, err := s.remoteObject(key)
	if err != nil {
		return err
	}
	return s.client.RemoveObject(ctx, s.cfg.Bucket, name, minio.RemoveObjectOptions{})
}

// DeleteRepository implements domain.RemoteContent.
func (s *Store) DeleteRepository(ctx context.Context, ns domain.NamespaceID, repo domain.ImageRepoID) error {
	for _, area := range []string{blobs, uploads} {
		dir, err := s.dir(area, ns, repo)
		if err != nil {
			return err
		}
		if err := s.clear(ctx, dir); err != nil {
			return err
		}
	}
	return nil
}

// clear deletes every object whose name starts with dir.
func (s *Store) clear(ctx context.Context, dir string) error {
	ctx, cancel := context.WithCancel(ctx) // ends the listing when returning early
	defer cancel()
	for o := range s.client.ListObjects(ctx, s.cfg.Bucket, minio.ListObjectsOptions{Prefix: dir, Recursive: true}) {
		if o.Err != nil {
			return o.Err
		}
		if err := s.client.RemoveObject(ctx, s.cfg.Bucket, o.Key, minio.RemoveObjectOptions{}); err != nil {
			return err
		}
	}
	return ctx.Err() // the listing may just end then
}

// SignedURL implements domain.BlobSigner.
func (s *Store) SignedURL(ctx context.Context, key domain.RemoteKey, ttl time.Duration) (string, error) {
	name, err := s.remoteObject(key)
	if err != nil {
		return "", err
	}
	u, err := s.signer.PresignedGetObject(ctx, s.cfg.Bucket, name, ttl, nil)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

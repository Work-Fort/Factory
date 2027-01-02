// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/config"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/blobcrypto"
	"github.com/Work-Fort/Factory/internal/infra/blobfs"
	"github.com/Work-Fort/Factory/internal/infra/blobs3"
	"github.com/Work-Fort/Factory/internal/infra/hive"
	"github.com/Work-Fort/Factory/internal/infra/httpapi"
	"github.com/Work-Fort/Factory/internal/infra/mtls"
	"github.com/Work-Fort/Factory/internal/infra/oidc"
	"github.com/Work-Fort/Factory/internal/infra/registryjwt"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
	"github.com/Work-Fort/Factory/web"
)

const shutdownTimeout = 10 * time.Second

// listenFunc opens a listener, as net.Listen does.
type listenFunc func(network, address string) (net.Listener, error)

// runDaemon serves on what listen opens until ctx ends or a listener fails.
func runDaemon(ctx context.Context, cfg *config.Config, listen listenFunc) (err error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return fmt.Errorf("log-level: %w", err)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	store, err := sqlstore.Open(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	imported, err := store.ImportBootstrapAdmins(ctx, cfg.BootstrapAdmins)
	if err != nil {
		return fmt.Errorf("import bootstrap admins: %w", err)
	}
	if imported {
		slog.Info("imported bootstrap admins", "count", len(cfg.BootstrapAdmins))
	}
	var files *blobfs.Store // nil: nothing may be written to the disk
	if cfg.DataDir != "" {
		if files, err = blobfs.Open(cfg.DataDir); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, files.Close()) }()
	}

	// Background work stops, and is waited for, before the stores close.
	ctx, cancel := context.WithCancel(ctx)
	var background sync.WaitGroup
	defer background.Wait()
	defer cancel()

	var tokens domain.TokenVerifier
	if cfg.OIDC.Issuer != "" {
		verifier, err := oidc.New(oidc.Config{
			Issuer: cfg.OIDC.Issuer, JWKSURL: cfg.OIDC.JWKSURL, Audiences: cfg.OIDC.Audiences,
			CACertFile: cfg.OIDC.CACertFile, CheckURL: config.CheckURL,
		})
		if err != nil {
			return err
		}
		background.Go(func() { verifier.Run(ctx) })
		tokens = verifier
	}
	var projects domain.ProjectDirectory
	if cfg.Hive.URL != "" {
		client, err := hive.New(hive.Config{URL: cfg.Hive.URL, CACertFile: cfg.Hive.CACertFile,
			CertFile: cfg.Hive.CertFile, KeyFile: cfg.Hive.KeyFile})
		if err != nil {
			return err
		}
		background.Go(func() { client.Run(ctx) })
		projects = client
	}

	signingKey, err := store.SigningKey(ctx, registryjwt.NewKey)
	if err != nil {
		return fmt.Errorf("registry signing key: %w", err)
	}
	registryTokens, err := registryjwt.New(store.FactoryID(), signingKey, time.Now)
	if err != nil {
		return err
	}
	stores := app.Stores{Repos: store, Settings: store, Uploads: store, Blobs: store, Manifests: store, Removals: store, Trash: store,
		Queue: store, Retention: store, Database: store.Contents()}
	var staging blobs3.Staging
	if files != nil { // or the interfaces would hold a nil pointer
		stores.Staging, stores.Local, staging = files, files, files
	}
	if cfg.S3.Endpoint != "" {
		objects, err := objectStorage(cfg.S3, staging)
		if err != nil {
			return err
		}
		stores.Remote = objects
	}
	if cfg.S3.EncryptionKeyFile != "" {
		ring, err := blobcrypto.LoadRing(cfg.S3.EncryptionKeyFile)
		if err != nil {
			return fmt.Errorf("s3-encryption-key-file: %w", err)
		}
		stores.Cipher = blobcrypto.New(store.FactoryID(), ring)
	}

	auth := app.NewAuthorizer(store, projects)
	registry := app.NewRegistry(stores, auth, registryTokens, time.Now)
	if err := registry.Start(ctx, cfg.StorageMode); err != nil {
		return fmt.Errorf("blob storage: %w", err)
	}
	background.Go(func() { registry.Run(ctx) })
	background.Go(func() { registry.Transfer(ctx) })
	health := app.NewHealth(store)
	api := &httpapi.API{
		Health:      health,
		Metrics:     httpapi.NewMetrics(Version, health, registry),
		Credentials: app.NewCredentials(store, tokens, time.Now),
		Exchange:    app.NewExchange(auth, store, store, registryTokens, time.Now),
		Registry:    registry,
		Control: app.NewControl(app.ControlStores{Namespaces: store, Repositories: store, Grants: store, Keys: store, Settings: store,
			Pins: store, Policies: store, Images: store}, auth, registry, time.Now, pageKey(signingKey)),
		FactoryID: store.FactoryID(),
		Service:   registryjwt.Audience(store.FactoryID()),
		Version:   Version,
		UI:        web.Files(),
	}
	servers, err := listeners(cfg, api)
	if err != nil {
		return err
	}
	return serve(ctx, servers, listen)
}

// pageKey derives the key for page tokens, which must be good for nothing else.
func pageKey(signingKey string) []byte {
	mac := hmac.New(sha256.New, []byte(signingKey))
	_, _ = mac.Write([]byte("factory page tokens")) // never fails
	return mac.Sum(nil)
}

func objectStorage(cfg config.S3, staging blobs3.Staging) (*blobs3.Store, error) {
	secret, err := os.ReadFile(cfg.SecretKeyFile)
	if err != nil {
		return nil, fmt.Errorf("s3-secret-key-file: %w", err)
	}
	return blobs3.New(blobs3.Config{Endpoint: cfg.Endpoint, PublicEndpoint: cfg.PublicEndpoint, Region: cfg.Region,
		Bucket: cfg.Bucket, Prefix: cfg.Prefix, AccessKeyID: cfg.AccessKeyID, SecretKey: strings.TrimSpace(string(secret)),
		PathStyle: cfg.PathStyle}, staging)
}

func listeners(cfg *config.Config, api *httpapi.API) ([]*http.Server, error) {
	server := api.Server(httpapi.Listener{Addr: cfg.Addr, PublicURL: cfg.PublicURL})
	servers := []*http.Server{server}
	if cfg.TLS.CertFile != "" {
		conf, err := mtls.ServerConfig(mtls.Files{Cert: cfg.TLS.CertFile, Key: cfg.TLS.KeyFile})
		if err != nil {
			return nil, fmt.Errorf("bearer-token listener: %w", err)
		}
		server.TLSConfig = conf
	}
	if cfg.MTLS.Addr != "" {
		conf, err := mtls.ServerConfig(mtls.Files{Cert: cfg.MTLS.CertFile, Key: cfg.MTLS.KeyFile, ClientCA: cfg.MTLS.ClientCAFile})
		if err != nil {
			return nil, fmt.Errorf("client-certificate listener: %w", err)
		}
		// Without a public URL: its clients must come back here for their tokens,
		// not to the other listener, which doesn't see certificates.
		server := api.Server(httpapi.Listener{Addr: cfg.MTLS.Addr, Certificate: mtls.Authenticator(cfg.MTLS.SANSuffix)})
		server.TLSConfig = conf
		servers = append(servers, server)
	}
	return servers, nil
}

// serve runs servers until ctx ends or one of them fails, then lets the
// requests under way finish.
func serve(ctx context.Context, servers []*http.Server, listen listenFunc) error {
	listeners := make([]net.Listener, 0, len(servers))
	for _, s := range servers {
		l, err := listen("tcp", s.Addr)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return err
		}
		listeners = append(listeners, l)
	}

	failed := make(chan error, len(servers))
	for i, s := range servers {
		slog.Info("listening", "addr", listeners[i].Addr().String(), "tls", s.TLSConfig != nil)
		go func() {
			if s.TLSConfig != nil {
				failed <- s.ServeTLS(listeners[i], "", "")
			} else {
				failed <- s.Serve(listeners[i])
			}
		}()
	}

	var err error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err = <-failed:
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	for _, s := range servers {
		if stop := s.Shutdown(ctx); stop != nil {
			// Transfers can take hours. Clients resume those that are cut here.
			slog.Warn("cutting the requests still under way", "err", stop)
			err = errors.Join(err, s.Close())
		}
	}
	return err
}

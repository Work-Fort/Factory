// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Work-Fort/Factory/internal/config"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// issuer is an OpenID Connect issuer whose key only the test has.
type issuer struct {
	*httptest.Server
	key *ecdsa.PrivateKey
}

const audience = "factory-control"

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	i := &issuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": i.URL, "jwks_uri": i.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "ES256", Use: "sig"}}})
	})
	i.Server = httptest.NewServer(mux)
	t.Cleanup(i.Close)
	return i
}

func (i *issuer) token(t *testing.T, sub string) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: i.key, KeyID: "k"}}, nil)
	must(t, err)
	token, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: i.URL, Subject: sub, Audience: jwt.Audience{audience},
		Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour))}).Serialize()
	must(t, err)
	return token
}

// anyPort has the system choose a port as the daemon binds it. One chosen before
// that could be taken by another test in between.
const anyPort = "127.0.0.1:0"

// factory is a running daemon. Each start gives it other addresses.
type factory struct {
	*testing.T
	cfg      *config.Config
	oidc     *issuer
	addr     string
	mtlsAddr string // empty without cfg.MTLS
	url      string // of addr
	client   *http.Client
	stop     func()
}

func configFor(t *testing.T, db string) (*config.Config, *issuer) {
	i := newIssuer(t)
	return &config.Config{Addr: anyPort, DB: db, DataDir: filepath.Join(t.TempDir(), "data"), LogLevel: "error",
		OIDC:            config.OIDC{Issuer: i.URL, Audiences: []string{audience}},
		BootstrapAdmins: []domain.Principal{{Type: domain.PrincipalUser, Name: "admin"}}}, i
}

// each runs test against a daemon of its own on each kind of database.
func each(t *testing.T, test func(f *factory)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		cfg, i := configFor(t, db)
		test(start(t, cfg, i))
	})
}

func start(t *testing.T, cfg *config.Config, i *issuer) *factory {
	t.Helper()
	f := &factory{T: t, cfg: cfg, oidc: i}
	f.client = &http.Client{Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	f.start()
	return f
}

func (f *factory) start() {
	f.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	bound := make(chan string, 2) // the addresses, in the order of the daemon's listeners
	go func() {
		ended <- runDaemon(ctx, f.cfg, func(network, address string) (net.Listener, error) {
			l, err := net.Listen(network, address)
			if err == nil {
				bound <- l.Addr().String()
			}
			return l, err
		})
	}()
	stopped := false
	f.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-ended:
			if err != nil {
				f.Errorf("the daemon ended with %v", err)
			}
		case <-time.After(20 * time.Second):
			f.Error("the daemon doesn't stop")
		}
	}
	f.Cleanup(f.stop)
	failed := func(err error) {
		f.Helper()
		stopped = true // ended has nothing more for stop
		cancel()
		f.Fatalf("the daemon did not start: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	address := func() string {
		f.Helper()
		select {
		case addr := <-bound:
			return addr
		case err := <-ended:
			failed(err)
		case <-time.After(time.Until(deadline)):
			f.Fatal("the daemon doesn't listen")
		}
		return ""
	}
	f.addr = address()
	f.url = "http://" + f.addr
	if f.cfg.TLS.CertFile != "" {
		f.url = "https://" + f.addr
	}
	if f.cfg.MTLS.Addr != "" {
		f.mtlsAddr = address()
	}
	if err := f.answers(ended, deadline); err != nil {
		failed(err)
	}
}

// answers waits until the daemon does, and fails if it has ended.
func (f *factory) answers(ended <-chan error, deadline time.Time) error {
	f.Helper()
	for {
		select {
		case err := <-ended:
			return fmt.Errorf("it ended: %w", err)
		default:
		}
		// Signed in, so that the issuer's keys are there too.
		if res, err := f.request("GET", f.url+"/api/v1/instance", "Bearer "+f.admin(), nil, nil); err == nil && res.code == 200 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("it doesn't answer")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *factory) admin() string { return f.oidc.token(f.T, "admin") }

type response struct {
	code   int
	header http.Header
	body   []byte
}

func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(r.body, &v); err != nil {
		t.Fatalf("not JSON: %q", r.body)
	}
	return v
}

func (f *factory) request(method, target, authorization string, header map[string]string, body []byte) (response, error) {
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return response{}, err
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := f.client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer res.Body.Close() //nolint:errcheck // only read
	data, err := io.ReadAll(res.Body)
	return response{res.StatusCode, res.Header, data}, err
}

// api calls the control API as the bearer of secret, and expects code.
func (f *factory) api(code int, secret, method, path string, body any) map[string]any {
	f.Helper()
	var data []byte
	header := map[string]string{}
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		must(f.T, err)
		header["Content-Type"] = "application/json"
	}
	res, err := f.request(method, f.url+"/api/v1"+path, "Bearer "+secret, header, data)
	must(f.T, err)
	if res.code != code {
		f.Fatalf("%s %s: got %d %s, want %d", method, path, res.code, res.body, code)
	}
	if len(res.body) == 0 {
		return nil
	}
	return res.json(f.T)
}

type obj = map[string]any

func (f *factory) namespace(slug, project string) string {
	f.Helper()
	in := obj{"slug": slug, "idempotency_key": rand.Text()}
	if project != "" {
		in["project_id"] = project
	}
	return f.api(201, f.admin(), "POST", "/namespaces", in)["namespace_id"].(string)
}

func (f *factory) repository(ns, name string) string {
	f.Helper()
	return f.api(201, f.admin(), "POST", "/namespaces/"+ns+"/repositories", obj{"name": name, "idempotency_key": rand.Text()})["image_repo_id"].(string)
}

func (f *factory) grant(principal, ns, repo string, capabilities ...string) (last string) {
	f.Helper()
	for _, c := range capabilities {
		last = f.api(201, f.admin(), "POST", "/grants", obj{"principal": principal, "capability": "registry:" + c,
			"namespace_id": ns, "image_repo_id": repo})["grant_id"].(string)
	}
	return last
}

// robot makes an API key with capabilities on a namespace.
func (f *factory) robot(ns string, capabilities ...string) string {
	f.Helper()
	k := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "robot"})
	f.grant(k["principal"].(string), ns, "", capabilities...)
	return k["key"].(string)
}

// login gets a registry token as docker login does, with secret as password.
func (f *factory) login(secret string, scopes ...string) string {
	f.Helper()
	req := &http.Request{Header: http.Header{}}
	req.SetBasicAuth("anyone", secret)
	res, err := f.request("GET", f.url+"/v2/token?"+url.Values{"scope": scopes}.Encode(), req.Header.Get("Authorization"), nil, nil)
	must(f.T, err)
	if res.code != 200 {
		f.Fatalf("no token: %d %s", res.code, res.body)
	}
	return res.json(f.T)["token"].(string)
}

func (f *factory) v2(method, path, token string, header map[string]string, body []byte) response {
	f.Helper()
	authorization := ""
	if token != "" {
		authorization = "Bearer " + token
	}
	target := path
	if strings.HasPrefix(path, "/") {
		target = f.url + path
	}
	res, err := f.request(method, target, authorization, header, body)
	must(f.T, err)
	return res
}

// waitForTransfer returns when one request holds a slot. Asking for the metrics
// needs none.
func (f *factory) waitForTransfer() {
	f.Helper()
	for deadline := time.Now().Add(20 * time.Second); !bytes.Contains(f.v2("GET", "/metrics", "", nil, nil).body, []byte("factory_transfers 1")); {
		if time.Now().After(deadline) {
			f.Fatal("no transfer has begun")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *factory) want(res response, code int) response {
	f.Helper()
	if res.code != code {
		f.Fatalf("got %d %s, want %d", res.code, res.body, code)
	}
	return res
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (f *factory) pushBlob(repo, token string, data []byte) string {
	f.Helper()
	d := digestOf(data)
	f.want(f.v2("POST", "/v2/"+repo+"/blobs/uploads/?digest="+d, token, nil, data), 201)
	return d
}

func descriptor(mediaType string, data []byte) obj {
	return obj{"mediaType": mediaType, "digest": digestOf(data), "size": len(data)}
}

const (
	dockerConfig = "application/vnd.docker.container.image.v1+json"
	dockerLayer  = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	ociConfig    = "application/vnd.oci.image.config.v1+json"
	ociLayer     = "application/vnd.oci.image.layer.v1.tar+gzip"
)

// image pushes the blobs of an image and returns its manifest.
func (f *factory) image(repo, token, mediaType, content string) []byte {
	f.Helper()
	config, layer := []byte(fmt.Sprintf(`{"architecture":%q}`, content)), []byte("layer "+content)
	f.pushBlob(repo, token, config)
	f.pushBlob(repo, token, layer)
	configType, layerType := ociConfig, ociLayer
	if mediaType == domain.MediaDockerManifest {
		configType, layerType = dockerConfig, dockerLayer
	}
	m, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": mediaType, "config": descriptor(configType, config),
		"layers": []obj{descriptor(layerType, layer)}})
	must(f.T, err)
	return m
}

func (f *factory) pushManifest(repo, ref, token, mediaType string, m []byte) string {
	f.Helper()
	res := f.want(f.v2("PUT", "/v2/"+repo+"/manifests/"+ref, token, map[string]string{"Content-Type": mediaType}, m), 201)
	if d := res.header.Get("Docker-Content-Digest"); d != digestOf(m) {
		f.Fatalf("stored as %q", d)
	}
	return digestOf(m)
}

// authority issues certificates.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newAuthority(t *testing.T) authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	must(t, err)
	cert, err := x509.ParseCertificate(der)
	must(t, err)
	return authority{cert, key}
}

// issue writes a certificate and its key to files in dir.
func (a authority) issue(t *testing.T, dir, name string, usage x509.ExtKeyUsage) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{name},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{usage}}, a.cert, key.Public(), a.key)
	must(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	must(t, err)
	certFile, keyFile = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	must(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	must(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

func (a authority) client(t *testing.T, certFile, keyFile string) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(a.cert)
	conf := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if certFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		must(t, err)
		conf.Certificates = []tls.Certificate{pair}
	}
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true}}
}

func pemOf(a authority) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw})
}

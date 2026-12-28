// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

// stallTimeout is how long a transfer may stand still. A whole one has no time
// limit, as blobs can be large.
const stallTimeout = time.Minute

const maxTags = 1000

// The error codes of the distribution specification.
const (
	codeBlobUnknown     = "BLOB_UNKNOWN"
	codeUploadInvalid   = "BLOB_UPLOAD_INVALID"
	codeUploadUnknown   = "BLOB_UPLOAD_UNKNOWN"
	codeDigestInvalid   = "DIGEST_INVALID"
	codeManifestBlob    = "MANIFEST_BLOB_UNKNOWN"
	codeManifestInvalid = "MANIFEST_INVALID"
	codeManifestUnknown = "MANIFEST_UNKNOWN"
	codeNameInvalid     = "NAME_INVALID"
	codeNameUnknown     = "NAME_UNKNOWN"
	codeSizeInvalid     = "SIZE_INVALID"
	codeUnauthorized    = "UNAUTHORIZED"
	codeDenied          = "DENIED"
	codeUnsupported     = "UNSUPPORTED"
	codeTooMany         = "TOOMANYREQUESTS"
	codeUnknown         = "UNKNOWN"
)

func writeOCIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"errors": []map[string]string{{"code": code, "message": msg}}})
}

// The routes below a repository. Names can have slashes, so a path is read from
// its end; the first that fits counts.
var registryRoutes = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"uploads", regexp.MustCompile(`^(.+)/blobs/uploads/?()$`)},
	{"upload", regexp.MustCompile(`^(.+)/blobs/uploads/([^/]+)$`)},
	{"blob", regexp.MustCompile(`^(.+)/blobs/([^/]+)$`)},
	{"manifest", regexp.MustCompile(`^(.+)/manifests/([^/]+)$`)},
	{"referrers", regexp.MustCompile(`^(.+)/referrers/([^/]+)$`)},
	{"tags", regexp.MustCompile(`^(.+)/tags/(list)$`)},
}

func parseRegistryPath(path string) (kind, name, ref string) {
	for _, route := range registryRoutes {
		if m := route.re.FindStringSubmatch(path); m != nil {
			return route.kind, m[1], m[2]
		}
	}
	return "", "", ""
}

// request is one request for a repository, after authorization.
type request struct {
	*listener
	w      http.ResponseWriter
	r      *http.Request
	name   string
	ref    string
	target app.Target
}

type operation struct {
	action  domain.Action
	missing string // the code of ErrNotFound
	run     func(*request) error
}

var operations = map[string]map[string]operation{
	"uploads": {http.MethodPost: {domain.ActionPush, codeNameUnknown, (*request).startUpload}},
	"upload": {
		http.MethodGet:    {domain.ActionPush, codeUploadUnknown, (*request).uploadStatus},
		http.MethodPatch:  {domain.ActionPush, codeUploadUnknown, (*request).patchUpload},
		http.MethodPut:    {domain.ActionPush, codeUploadUnknown, (*request).finishUpload},
		http.MethodDelete: {domain.ActionPush, codeUploadUnknown, (*request).cancelUpload},
	},
	"blob": {
		http.MethodGet:    {domain.ActionPull, codeBlobUnknown, (*request).getBlob},
		http.MethodHead:   {domain.ActionPull, codeBlobUnknown, (*request).getBlob},
		http.MethodDelete: {domain.ActionDelete, codeBlobUnknown, (*request).deleteBlob},
	},
	"manifest": {
		http.MethodGet:    {domain.ActionPull, codeManifestUnknown, (*request).getManifest},
		http.MethodHead:   {domain.ActionPull, codeManifestUnknown, (*request).getManifest},
		http.MethodPut:    {domain.ActionPush, codeNameUnknown, (*request).putManifest},
		http.MethodDelete: {domain.ActionDelete, codeManifestUnknown, (*request).deleteManifest},
	},
	"referrers": {http.MethodGet: {domain.ActionPull, codeManifestUnknown, (*request).referrers}},
	"tags":      {http.MethodGet: {domain.ActionPull, codeNameUnknown, (*request).tags}},
}

// registry serves /v2/. It takes registry tokens and nothing else.
func (l *listener) registry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	token = strings.TrimSpace(token)
	if path == "" {
		if _, err := l.Registry.Check(token); err != nil {
			l.refuse(w, r, err, nil, "")
			return
		}
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	kind, name, ref := parseRegistryPath(path)
	if kind == "" {
		// Not even which paths exist is for those without a token.
		if _, err := l.Registry.Check(token); err != nil {
			l.refuse(w, r, err, nil, "")
			return
		}
		writeOCIError(w, http.StatusNotFound, codeUnsupported, "no such endpoint")
		return
	}
	op, ok := operations[kind][r.Method]
	if !ok {
		writeOCIError(w, http.StatusMethodNotAllowed, codeUnsupported, "the method is not supported here")
		return
	}
	scopes := scopesFor(name, op.action, r)
	target, err := l.Registry.Authorize(r.Context(), token, name, op.action)
	if err != nil {
		l.refuse(w, r, err, scopes, codeNameInvalid)
		return
	}
	done, err := l.Registry.Begin(r.Context())
	if err != nil {
		l.refuse(w, r, err, scopes, op.missing)
		return
	}
	defer done()
	if err := op.run(&request{l, w, r, name, ref, target}); err != nil {
		l.refuse(w, r, err, scopes, op.missing)
	}
}

// scopesFor returns the scopes a client needs. Pushing needs to pull as well,
// for clients look first at what is there.
func scopesFor(name string, action domain.Action, r *http.Request) []string {
	if _, _, ok := domain.SplitFullName(name); !ok {
		return nil
	}
	actions := string(action)
	if action == domain.ActionPush {
		actions = "pull,push"
	}
	out := []string{"repository:" + name + ":" + actions}
	if from := r.URL.Query().Get("from"); from != "" && r.URL.Query().Get("mount") != "" {
		if _, _, ok := domain.SplitFullName(from); ok {
			out = append(out, "repository:"+from+":pull")
		}
	}
	return out
}

func (l *listener) refuse(w http.ResponseWriter, r *http.Request, err error, scopes []string, missing string) {
	status, msg := statusOf(r, err)
	code := codeUnknown
	switch {
	case status == http.StatusUnauthorized:
		code = codeUnauthorized
		w.Header().Set("WWW-Authenticate", l.challenge(r, scopes, errors.Is(err, domain.ErrInsufficientScope)))
	case status == http.StatusForbidden || status == http.StatusConflict:
		code = codeDenied
	case errors.Is(err, domain.ErrBusy):
		code = codeTooMany
		w.Header().Set("Retry-After", "1")
	case errors.Is(err, domain.ErrNotFound):
		code = missing
	case errors.Is(err, domain.ErrTooLarge):
		code = codeSizeInvalid
	case errors.Is(err, domain.ErrOffset):
		code = codeUploadInvalid
	case errors.Is(err, domain.ErrDigestMismatch), errors.Is(err, domain.ErrUnsupportedDigest):
		code = codeDigestInvalid
	case errors.Is(err, domain.ErrManifestInvalid):
		code = codeManifestInvalid
	case errors.Is(err, domain.ErrManifestBlobUnknown):
		code = codeManifestBlob
	case errors.Is(err, domain.ErrInvalid):
		code = codeNameInvalid
	}
	writeOCIError(w, status, code, msg)
}

// body reads the request, and gives up when nothing arrives for a while.
func (q *request) body() (io.Reader, func()) {
	c := http.NewResponseController(q.w)
	return stallReader{q.r.Body, c.SetReadDeadline}, func() { _ = c.SetReadDeadline(time.Time{}) }
}

// stallReader puts the deadline off at every read. A connection that has no
// deadlines goes without.
type stallReader struct {
	io.Reader
	deadline func(time.Time) error
}

func (s stallReader) Read(p []byte) (int, error) {
	_ = s.deadline(time.Now().Add(stallTimeout))
	return s.Reader.Read(p)
}

type stallSeeker struct {
	stallReader
	io.Seeker
}

func (q *request) uploadLocation(u domain.Upload) {
	h := q.w.Header()
	h.Set("Location", "/v2/"+q.name+"/blobs/uploads/"+u.ID)
	h.Set("Range", "0-"+strconv.FormatInt(max(u.Offset-1, 0), 10))
	h.Set("Docker-Upload-UUID", u.ID)
}

func (q *request) created(kind string, d domain.Digest) {
	h := q.w.Header()
	h.Set("Location", "/v2/"+q.name+"/"+kind+"/"+string(d))
	h.Set("Docker-Content-Digest", string(d))
	q.w.WriteHeader(http.StatusCreated)
}

func (q *request) startUpload() error {
	query := q.r.URL.Query()
	if mount := query.Get("mount"); mount != "" && query.Get("from") != "" {
		d, err := domain.ParseDigest(mount)
		if err != nil {
			return err
		}
		mounted, err := q.Registry.Mount(q.r.Context(), q.target, query.Get("from"), d)
		if err != nil {
			return err
		}
		if mounted {
			q.created("blobs", d)
			return nil
		}
	}
	var digest domain.Digest
	if query.Has("digest") {
		var err error
		if digest, err = domain.ParseDigest(query.Get("digest")); err != nil {
			return err
		}
	}
	u, err := q.Registry.StartUpload(q.r.Context(), q.target)
	if err != nil {
		return err
	}
	if digest != "" { // the whole blob is in this request
		return q.finish(u.ID, nil, digest)
	}
	q.uploadLocation(u)
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

func (q *request) uploadStatus() error {
	u, err := q.Registry.Upload(q.r.Context(), q.target, q.ref)
	if err != nil {
		return err
	}
	q.uploadLocation(u)
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

// chunkStart reads where the request says that its chunk starts.
func (q *request) chunkStart() (*int64, error) {
	value := q.r.Header.Get("Content-Range")
	if value == "" {
		return nil, nil
	}
	first, last, _ := strings.Cut(strings.TrimPrefix(value, "bytes "), "-")
	last, _, _ = strings.Cut(last, "/")
	start, err1 := strconv.ParseInt(first, 10, 64)
	end, err2 := strconv.ParseInt(last, 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start-1 ||
		(q.r.ContentLength >= 0 && q.r.ContentLength != end-start+1) {
		return nil, fmt.Errorf("%w: malformed Content-Range", domain.ErrOffset)
	}
	return &start, nil
}

func (q *request) patchUpload() error {
	start, err := q.chunkStart()
	if err != nil {
		return err
	}
	body, done := q.body()
	defer done()
	u, err := q.Registry.Append(q.r.Context(), q.target, q.ref, start, body)
	if err != nil {
		if errors.Is(err, domain.ErrOffset) {
			q.uploadLocation(u)
		}
		return err
	}
	q.uploadLocation(u)
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

func (q *request) finishUpload() error {
	d, err := domain.ParseDigest(q.r.URL.Query().Get("digest"))
	if err != nil {
		return err
	}
	start, err := q.chunkStart()
	if err != nil {
		return err
	}
	return q.finish(q.ref, start, d)
}

func (q *request) finish(id string, start *int64, d domain.Digest) error {
	body, done := q.body()
	defer done()
	if err := q.Registry.Finish(q.r.Context(), q.target, id, start, body, d); err != nil {
		return err
	}
	q.created("blobs", d)
	return nil
}

func (q *request) cancelUpload() error {
	if err := q.Registry.Cancel(q.r.Context(), q.target, q.ref); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (q *request) getBlob() error {
	d, err := domain.ParseDigest(q.ref)
	if err != nil {
		return err
	}
	h := q.w.Header()
	describe := func() {
		h.Set("Docker-Content-Digest", string(d))
		h.Set("ETag", strconv.Quote(string(d)))
		h.Set("Content-Type", "application/octet-stream")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	if q.r.Method == http.MethodHead {
		b, err := q.Registry.Blob(q.r.Context(), q.target, d)
		if err != nil {
			return err
		}
		describe()
		h.Set("Accept-Ranges", "bytes")
		h.Set("Content-Length", strconv.FormatInt(b.Size, 10))
		q.w.WriteHeader(http.StatusOK)
		return nil
	}
	got, err := q.Registry.Download(q.r.Context(), q.target, d)
	if err != nil {
		return err
	}
	if got.URL != "" {
		h.Set("Docker-Content-Digest", string(d))
		h.Set("Location", got.URL)
		h.Set("Cache-Control", "no-store") // the link is only for this client, and ends soon
		h.Set("Referrer-Policy", "no-referrer")
		q.w.WriteHeader(http.StatusTemporaryRedirect)
		return nil
	}
	defer got.Content.Close() //nolint:errcheck // only read
	describe()
	c := http.NewResponseController(q.w)
	defer func() { _ = c.SetWriteDeadline(time.Time{}) }()
	http.ServeContent(q.w, q.r, "", time.Time{}, stallSeeker{stallReader{got.Content, c.SetWriteDeadline}, got.Content})
	return nil
}

func (q *request) deleteBlob() error {
	d, err := domain.ParseDigest(q.ref)
	if err != nil {
		return err
	}
	if err := q.Registry.DeleteBlob(q.r.Context(), q.target, d); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

func (q *request) getManifest() error {
	m, err := q.Registry.Manifest(q.r.Context(), q.target, q.ref)
	if err != nil {
		return err
	}
	h := q.w.Header()
	h.Set("Docker-Content-Digest", string(m.Digest))
	h.Set("ETag", strconv.Quote(string(m.Digest)))
	h.Set("Content-Type", m.MediaType)
	h.Set("Content-Length", strconv.Itoa(len(m.Body)))
	h.Set("Cache-Control", "private, no-cache") // tags move
	h.Set("X-Content-Type-Options", "nosniff")
	q.w.WriteHeader(http.StatusOK)
	if q.r.Method != http.MethodHead {
		_, _ = q.w.Write(m.Body) // the client may be gone
	}
	return nil
}

func (q *request) putManifest() error {
	body, done := q.body()
	defer done()
	mediaType, _, _ := strings.Cut(q.r.Header.Get("Content-Type"), ";")
	m, err := q.Registry.PutManifest(q.r.Context(), q.target, q.ref, strings.TrimSpace(mediaType), body)
	if err != nil {
		return err
	}
	if m.Subject != "" {
		q.w.Header().Set("OCI-Subject", string(m.Subject))
	}
	q.created("manifests", m.Digest)
	return nil
}

func (q *request) deleteManifest() error {
	if err := q.Registry.DeleteManifest(q.r.Context(), q.target, q.ref); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

func (q *request) referrers() error {
	d, err := domain.ParseDigest(q.ref)
	if err != nil {
		return err
	}
	found, err := q.Registry.Referrers(q.r.Context(), q.target, d)
	if err != nil {
		return err
	}
	wanted := q.r.URL.Query().Get("artifactType")
	if wanted != "" {
		q.w.Header().Set("OCI-Filters-Applied", "artifactType")
	}
	manifests := []domain.Descriptor{}
	for _, m := range found {
		if wanted == "" || m.ArtifactType == wanted {
			manifests = append(manifests, domain.Descriptor{MediaType: m.MediaType, Digest: m.Digest, Size: int64(len(m.Body)),
				ArtifactType: m.ArtifactType, Annotations: m.Annotations})
		}
	}
	q.w.Header().Set("Content-Type", domain.MediaOCIIndex)
	writeJSON(q.w, http.StatusOK, map[string]any{"schemaVersion": 2, "mediaType": domain.MediaOCIIndex, "manifests": manifests})
	return nil
}

func (q *request) tags() error {
	query, limit := q.r.URL.Query(), maxTags
	if n := query.Get("n"); n != "" {
		asked, err := strconv.Atoi(n)
		if err != nil || asked < 0 {
			return fmt.Errorf("%w: malformed n", domain.ErrInvalid)
		}
		limit = min(asked, maxTags)
	}
	tags := []string{}
	if limit > 0 {
		found, err := q.Registry.Tags(q.r.Context(), q.target, query.Get("last"), limit+1) // one more, to see if there are more
		if err != nil {
			return err
		}
		if len(found) > limit {
			found = found[:limit]
			next := url.Values{"n": {strconv.Itoa(limit)}, "last": {found[limit-1]}}
			q.w.Header().Set("Link", "</v2/"+q.name+"/tags/list?"+next.Encode()+`>; rel="next"`)
		}
		tags = append(tags, found...)
	}
	writeJSON(q.w, http.StatusOK, map[string]any{"name": q.name, "tags": tags})
	return nil
}

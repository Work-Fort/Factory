// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

func toRule(r domain.RetentionRule) *factoryv1.RetentionRule {
	return &factoryv1.RetentionRule{Enabled: r.Enabled, KeepLastTags: r.KeepLastTags, MaxAgeDays: r.MaxAgeDays}
}

// ownRule returns nil for a rule that is missing.
func ownRule(r *factoryv1.RetentionRule) *domain.RetentionRule {
	if r == nil {
		return nil
	}
	return &domain.RetentionRule{Enabled: r.Enabled, KeepLastTags: r.KeepLastTags, MaxAgeDays: r.MaxAgeDays}
}

func toRetentionPolicy(r domain.ImageRepository, p domain.RetentionPolicy) *factoryv1.RetentionPolicy {
	out := &factoryv1.RetentionPolicy{FactoryId: string(r.FactoryID), ImageRepoId: string(r.ID),
		Source:        factoryv1.RetentionPolicySource_RETENTION_POLICY_SOURCE_DEFAULT,
		EffectiveRule: toRule(p.Effective()), FortDefault: toRule(p.Default.Rule),
		Revision: p.Revision, FortDefaultRevision: p.Default.Revision, UpdatedAt: stamp(p.UpdatedAt)}
	if p.Custom != nil {
		out.Source, out.CustomRule = factoryv1.RetentionPolicySource_RETENTION_POLICY_SOURCE_CUSTOM, toRule(*p.Custom)
	}
	return out
}

func toPreview(r domain.ImageRepository, p app.Preview) *factoryv1.PreviewRetentionResponse {
	s := p.RetentionSnapshot
	out := &factoryv1.PreviewRetentionResponse{FactoryId: string(r.FactoryID), ImageRepoId: string(r.ID), AsOf: stamp(s.AsOf),
		Cutoff: stamp(s.Cutoff), ExpiresAt: stamp(s.ExpiresAt), EffectiveRule: toRule(s.Rule),
		TotalTags: int64(len(s.Tags)), TotalManifests: int64(len(s.Manifests)), ManifestBytes: s.ManifestBytes,
		NextPageToken: p.Next, PreviewToken: p.Token}
	if p.Effects {
		out.EstimatedReclaimableBytes = &s.Reclaimable
	}
	for _, t := range p.Tags {
		out.Tags = append(out.Tags, &factoryv1.RetentionTagCandidate{Tag: t.Name, Digest: string(t.Digest), UpdatedAt: stamp(t.UpdatedAt)})
	}
	for _, m := range p.Manifests {
		out.Manifests = append(out.Manifests, &factoryv1.RetentionManifestCandidate{Digest: string(m.Digest), MediaType: m.MediaType, SizeBytes: m.Size})
	}
	return out
}

// pruningRoutes are the retention policies, what they delete, and what is stored.
func (l *listener) pruningRoutes(handle handler) {
	const repo = "/api/v1/repositories/{id}"
	c := l.Control
	id := func(r *http.Request) domain.ImageRepoID { return domain.ImageRepoID(r.PathValue("id")) }
	fort := func(d domain.RetentionDefault) (answer, error) {
		return message(http.StatusOK, &factoryv1.FortRetentionPolicy{FactoryId: string(l.FactoryID), Rule: toRule(d.Rule),
			Revision: d.Revision, UpdatedAt: stamp(d.UpdatedAt)})
	}

	handle("GET /api/v1/retention-policy", func(r *http.Request, by domain.Caller) (answer, error) {
		d, err := c.RetentionDefault(r.Context(), by)
		if err != nil {
			return answer{}, err
		}
		return fort(d)
	})
	handle("PUT /api/v1/retention-policy", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.UpdateFortRetentionPolicyRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		d, err := c.SetRetentionDefault(r.Context(), by, ownRule(m.Rule), m.ExpectedRevision)
		if err != nil {
			return answer{}, err
		}
		return fort(d)
	})
	handle("GET "+repo+"/retention-policy", func(r *http.Request, by domain.Caller) (answer, error) {
		in, p, err := c.RetentionPolicy(r.Context(), by, id(r))
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toRetentionPolicy(in, p))
	})
	handle("PUT "+repo+"/retention-policy", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.UpdateRetentionPolicyRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		choice := app.RetentionChoice{Rule: ownRule(m.Rule), Expected: m.ExpectedRevision, ExpectedDefault: m.ExpectedFortDefaultRevision}
		switch m.Source {
		case factoryv1.RetentionPolicySource_RETENTION_POLICY_SOURCE_DEFAULT:
			choice.Default = true
		case factoryv1.RetentionPolicySource_RETENTION_POLICY_SOURCE_CUSTOM:
		default:
			choice.Unknown = true
		}
		in, p, err := c.SetRetentionPolicy(r.Context(), by, id(r), choice)
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toRetentionPolicy(in, p))
	})
	handle("GET "+repo+"/storage", func(r *http.Request, by domain.Caller) (answer, error) {
		in, u, at, err := c.RepositoryStorage(r.Context(), by, id(r))
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, &factoryv1.RepositoryStorage{FactoryId: string(in.FactoryID), ImageRepoId: string(in.ID), AsOf: stamp(at),
			LiveBytes: &u.Used, PinnedBytes: &u.Pinned, ImmutableTagBytes: &u.Immutable, UnpinnedBytes: &u.Unpinned,
			UnreferencedBytes: &u.Unreferenced, EstimatedReclaimableBytes: u.Reclaimable,
			PinnedDigests: &u.PinnedDigests, ProtectedTags: &u.ProtectedTags, RetentionPolicy: toRetentionPolicy(in, u.Policy)})
	})
	handle("POST "+repo+"/retention/preview", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.PreviewRetentionRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		in, p, err := c.PreviewRetention(r.Context(), by, id(r), ownRule(m.CandidateRule), app.Page{Size: int(m.PageSize), Token: m.PageToken})
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toPreview(in, p))
	})
	handle("POST "+repo+"/retention/apply", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.ApplyRetentionRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		in, o, effects, err := c.ApplyRetention(r.Context(), by, id(r), m.PreviewToken, m.Confirm, m.IdempotencyKey)
		if err != nil {
			return answer{}, err
		}
		out := &factoryv1.ApplyRetentionResponse{FactoryId: string(in.FactoryID), ImageRepoId: string(in.ID),
			DeletedTags: o.Tags, DeletedManifests: o.Manifests, DeletedManifestBytes: o.ManifestBytes,
			SkippedTagsTotal: o.SkippedTags.Total, SkippedTags: o.SkippedTags.First, SkippedTagsTruncated: o.SkippedTags.Truncated(),
			SkippedManifestsTotal: o.SkippedManifests.Total, SkippedManifests: o.SkippedManifests.First,
			SkippedManifestsTruncated: o.SkippedManifests.Truncated()}
		if effects {
			out.QueuedGcBlobs, out.QueuedGcBlobBytes = &o.Queued.Blobs, &o.Queued.Bytes
		}
		return message(http.StatusOK, out)
	})

	// The path is the same in every service.
	handle("GET /v1/storage/usage", func(r *http.Request, by domain.Caller) (answer, error) {
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		page.Query = "" // not of this route
		u, err := c.StorageUsage(r.Context(), by, r.URL.Query().Get("bucket_kind"), page)
		if err != nil {
			return answer{}, err
		}
		out := &commonv1.StorageUsage{Service: "factory", AsOf: stamp(u.AsOf), FortTotalsWithheld: u.Totals == nil,
			VisibleLiveBytes: u.Visible, NextPageToken: u.Next}
		if u.Totals != nil {
			out.FortTotals = &commonv1.StorageTotals{LiveBytes: u.Totals.Live, PendingGcBytes: u.Totals.PendingGC}
			if u.Totals.Live == nil {
				out.Incomplete, out.IncompleteReason = true, commonv1.StorageIncompleteReason_STORAGE_INCOMPLETE_REASON_NOT_MEASURED
			}
		}
		for _, repo := range u.Page {
			b := &commonv1.StorageBucket{Kind: "repo", Id: string(repo.ID), Name: repo.FullName(), LiveBytes: &repo.UsedBytes}
			if n, ok := u.Reclaimable[repo.ID]; ok {
				b.EstimatedReclaimableBytes = &n
			}
			out.Buckets = append(out.Buckets, b)
		}
		a, err := message(http.StatusOK, out)
		a.cache = "private, no-store"
		return a, err
	})
}

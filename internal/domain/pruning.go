// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

// RetentionRule says which tags are kept: those that either criterion keeps. 0
// turns a criterion off.
type RetentionRule struct {
	Enabled      bool  // whether Tidy deletes by it
	KeepLastTags int32 // keeps so many of the newest
	MaxAgeDays   int32 // keeps those that are younger
}

// maxAgeDays is about a century, which a time.Duration can hold.
const maxAgeDays = 36500

// HasCriterion reports whether the rule keeps anything. One that doesn't is not
// configured, and never means that everything is deleted.
func (r RetentionRule) HasCriterion() bool { return r.KeepLastTags > 0 || r.MaxAgeDays > 0 }

// Check checks a rule that is to be saved, which is called field in the request.
func (r RetentionRule) Check(field string) error {
	switch {
	case r.KeepLastTags < 0:
		return Invalid(field, "keep_last_tags can't be negative")
	case r.MaxAgeDays < 0 || r.MaxAgeDays > maxAgeDays:
		return Invalid(field, "max_age_days must be between 0 and %d", maxAgeDays)
	case r.Enabled && !r.HasCriterion():
		return Invalid(field, "it needs keep_last_tags or max_age_days to be enabled")
	}
	return nil
}

// Cutoff is the time after which a tag is too young at now, or zero without that
// criterion.
func (r RetentionRule) Cutoff(now time.Time) time.Time {
	if r.MaxAgeDays <= 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(r.MaxAgeDays) * 24 * time.Hour)
}

// RetentionDefault is the rule of all repositories without one of their own.
type RetentionDefault struct {
	Rule      RetentionRule
	Revision  int64
	UpdatedAt time.Time // zero: never set
}

// RetentionPolicy is the rule of a repository. Its revision only goes up, also
// when it goes back to the default.
type RetentionPolicy struct {
	RepoID    ImageRepoID
	Custom    *RetentionRule // nil: the default counts
	Default   RetentionDefault
	Revision  int64
	UpdatedAt time.Time // zero: never set
}

// Effective is the rule that counts.
func (p RetentionPolicy) Effective() RetentionRule {
	if p.Custom != nil {
		return *p.Custom
	}
	return p.Default.Rule
}

// TagBinding is a tag as it was at some time.
type TagBinding struct {
	Name      string
	Digest    Digest
	UpdatedAt time.Time // zero: unknown
}

// ManifestRecord is a manifest without its body.
type ManifestRecord struct {
	Digest    Digest
	MediaType string
	Size      int64     // of the body
	TouchedAt time.Time // the last push
}

// BlobRecord is a blob as retention sees it.
type BlobRecord struct {
	Size     int64
	PushedAt time.Time
}

// Contents is all that one repository has, without any bytes.
type Contents struct {
	Tags      []TagBinding
	Pins      []Digest
	Policy    TagPolicy
	Manifests map[Digest]ManifestRecord
	Keeps     map[Digest][]Digest // an index its children, a subject its referrers
	Needs     map[Digest][]Digest // the blobs of a manifest
	Blobs     map[Digest]BlobRecord
	// Uploading says that an upload is unfinished. Nobody knows which manifests
	// and blobs the image that it is for will need.
	Uploading bool
}

type digests map[Digest]struct{}

func (s digests) has(d Digest) bool { _, ok := s[d]; return ok }

// reach returns the roots and all that they keep.
func (c *Contents) reach(roots []Digest) digests {
	found := digests{}
	for next := slices.Clone(roots); len(next) > 0; {
		d := next[len(next)-1]
		next = next[:len(next)-1]
		if !found.has(d) {
			found[d] = struct{}{}
			next = append(next, c.Keeps[d]...)
		}
	}
	return found
}

// immutable are the digests that immutable tags point to.
func (c *Contents) immutable() (out []Digest) {
	for _, t := range c.Tags {
		if c.Policy.Protects(t.Name) {
			out = append(out, t.Digest)
		}
	}
	return out
}

// Surplus returns the tags that rule doesn't keep, the oldest first. A tag that
// was updated after cutoff is kept, if there is one. Nothing that a pin or an
// immutable tag protects is among them, whatever the rule says.
func (c *Contents) Surplus(rule RetentionRule, cutoff time.Time) []TagBinding {
	if !rule.HasCriterion() {
		return nil
	}
	protected := c.reach(append(c.immutable(), c.Pins...))
	newest := slices.Clone(c.Tags)
	slices.SortFunc(newest, func(a, b TagBinding) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(a.Name, b.Name))
	})
	var out []TagBinding
	for i, t := range newest {
		switch {
		case i < int(rule.KeepLastTags):
		case !cutoff.IsZero() && (t.UpdatedAt.IsZero() || t.UpdatedAt.After(cutoff)):
		case c.Policy.Protects(t.Name) || protected.has(t.Digest):
		default:
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b TagBinding) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// Without takes tags away.
func (c *Contents) Without(gone []TagBinding) *Contents {
	names := map[string]bool{}
	for _, t := range gone {
		names[t.Name] = true
	}
	out := *c
	out.Tags = slices.DeleteFunc(slices.Clone(c.Tags), func(t TagBinding) bool { return names[t.Name] })
	return &out
}

// Unneeded returns the manifests that nothing leads to, by digest. Those pushed
// since grace are kept, with all they need and what refers to them. While
// something is uploaded, all are.
func (c *Contents) Unneeded(grace time.Time) []ManifestRecord {
	if c.Uploading {
		return nil
	}
	roots := slices.Clone(c.Pins)
	for _, t := range c.Tags {
		roots = append(roots, t.Digest)
	}
	for d, m := range c.Manifests {
		if !m.TouchedAt.Before(grace) {
			roots = append(roots, d)
		}
	}
	live := c.reach(roots)
	var out []ManifestRecord
	for d, m := range c.Manifests {
		if !live.has(d) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b ManifestRecord) int { return cmp.Compare(a.Digest, b.Digest) })
	return out
}

// Outermost returns up to limit of the manifests in dead, such that none of the
// others keeps one of them: so an index never outlives its children.
func (c *Contents) Outermost(dead []ManifestRecord, limit int) []ManifestRecord {
	if len(dead) <= limit {
		return dead
	}
	keepers, byDigest := map[Digest]int{}, map[Digest]ManifestRecord{}
	for _, m := range dead {
		byDigest[m.Digest] = m
		for _, d := range c.Keeps[m.Digest] {
			keepers[d]++
		}
	}
	var out, next []ManifestRecord
	for _, m := range dead {
		if keepers[m.Digest] == 0 {
			next = append(next, m)
		}
	}
	for len(next) > 0 && len(out) < limit {
		m := next[0]
		next, out = next[1:], append(out, m)
		for _, d := range c.Keeps[m.Digest] {
			if keepers[d]--; keepers[d] == 0 {
				if child, ok := byDigest[d]; ok {
					next = append(next, child)
				}
			}
		}
	}
	return out
}

// Freed returns what garbage collection could delete of the repository's blobs
// once the manifests in gone are deleted, and which part of that only they need.
// elsewhere says whether another repository needs a blob, as collections go by
// that too.
func (c *Contents) Freed(gone []ManifestRecord, grace time.Time, elsewhere func(Digest) bool) (all, theirs Amount) {
	dead := digests{}
	for _, m := range gone {
		dead[m.Digest] = struct{}{}
	}
	needed, orphaned := digests{}, digests{}
	for m, blobs := range c.Needs {
		to := needed
		if dead.has(m) {
			to = orphaned
		}
		for _, b := range blobs {
			to[b] = struct{}{}
		}
	}
	for d, b := range c.Blobs {
		if needed.has(d) || !b.PushedAt.Before(grace) || elsewhere(d) || (c.Uploading && !orphaned.has(d)) {
			continue
		}
		all.Blobs, all.Bytes = all.Blobs+1, all.Bytes+b.Size
		if orphaned.has(d) {
			theirs.Blobs, theirs.Bytes = theirs.Blobs+1, theirs.Bytes+b.Size
		}
	}
	return all, theirs
}

// Breakdown says what the bytes of a repository are there for. The counts
// overlap, and don't add up to anything.
type Breakdown struct {
	Pinned       int64 // reachable from pins
	Immutable    int64 // reachable from immutable tags
	Unpinned     int64 // reachable from other tags only
	Unreferenced int64 // not reachable from any tag or pin

	PinnedDigests, ProtectedTags int64
}

// Breakdown counts each manifest and blob once in every part.
func (c *Contents) Breakdown() Breakdown {
	immutable := c.immutable()
	var tagged []Digest
	for _, t := range c.Tags {
		tagged = append(tagged, t.Digest)
	}
	part := func(roots ...Digest) (manifests, blobs digests) {
		manifests, blobs = c.reach(roots), digests{}
		for m := range manifests {
			for _, b := range c.Needs[m] {
				blobs[b] = struct{}{}
			}
		}
		return manifests, blobs
	}
	pinned, pinnedBlobs := part(c.Pins...)
	fixed, fixedBlobs := part(immutable...)
	all, allBlobs := part(append(tagged, c.Pins...)...)
	out := Breakdown{PinnedDigests: int64(len(c.Pins)), ProtectedTags: int64(len(immutable))}
	add := func(size int64, pin, fix, any bool) {
		if pin {
			out.Pinned += size
		}
		if fix {
			out.Immutable += size
		}
		if any && !pin && !fix {
			out.Unpinned += size
		}
		if !any {
			out.Unreferenced += size
		}
	}
	for d, m := range c.Manifests {
		add(m.Size, pinned.has(d), fixed.has(d), all.has(d))
	}
	for d, b := range c.Blobs {
		add(b.Size, pinnedBlobs.has(d), fixedBlobs.has(d), allBlobs.has(d))
	}
	return out
}

// RetentionSnapshot is what a rule would delete from a repository at a time. It
// never changes.
type RetentionSnapshot struct {
	ID              string
	RepoID          ImageRepoID
	Unsaved         bool // Rule is not the policy's, so this is only to look at
	Rule            RetentionRule
	Revision        int64 // of the policy
	DefaultRevision int64
	AsOf            time.Time
	Cutoff          time.Time // zero: none
	Grace           time.Time // manifests pushed since then are kept
	ExpiresAt       time.Time
	Tags            []TagBinding     // the oldest first
	Manifests       []ManifestRecord // by digest
	ManifestBytes   int64
	Reclaimable     int64 // depends on other repositories: not for everyone
}

// Recheck says which candidates still qualify. The others are skipped: those
// that are gone, were moved or pushed again, or are protected or needed by now.
// It fails with a StaleError if the policy or the default has changed. grace is
// that of now.
//
// What qualifies only now stays, so manifests are judged by the tags that are
// left once only the returned ones are deleted.
func (s *RetentionSnapshot) Recheck(c *Contents, p RetentionPolicy, grace time.Time) (tags []TagBinding, manifests []ManifestRecord, err error) {
	if p.Revision != s.Revision || p.Default.Revision != s.DefaultRevision {
		return nil, nil, &StaleError{Field: "preview_token", Problem: "the retention policy has changed: make a new preview"}
	}
	if s.Grace.Before(grace) {
		grace = s.Grace
	}
	there, surplus := map[string]TagBinding{}, map[string]bool{}
	for _, t := range c.Tags {
		there[t.Name] = t
	}
	for _, t := range c.Surplus(s.Rule, s.Cutoff) {
		surplus[t.Name] = true
	}
	for _, was := range s.Tags {
		now, ok := there[was.Name]
		if !ok || now.Digest != was.Digest || !now.UpdatedAt.Equal(was.UpdatedAt) || !surplus[was.Name] {
			continue
		}
		tags = append(tags, now)
	}
	unneeded := digests{}
	for _, m := range c.Without(tags).Unneeded(grace) {
		unneeded[m.Digest] = struct{}{}
	}
	for _, was := range s.Manifests {
		now, ok := c.Manifests[was.Digest]
		if !ok || !unneeded.has(was.Digest) {
			continue
		}
		manifests = append(manifests, now)
	}
	return tags, manifests, nil
}

// maxSkipped is how many skipped candidates are named.
const maxSkipped = 100

// Skipped counts candidates that were not deleted, as they were gone already or
// no longer qualified, and names the first.
type Skipped struct {
	Total int64
	First []string
}

// Truncated reports whether some are not named.
func (s Skipped) Truncated() bool { return s.Total > int64(len(s.First)) }

func skipped(left map[string]bool) Skipped {
	names := slices.Sorted(maps.Keys(left))
	return Skipped{int64(len(names)), names[:min(len(names), maxSkipped)]}
}

// RetentionOutcome is what was deleted.
type RetentionOutcome struct {
	Tags             int64
	Manifests        int64
	ManifestBytes    int64
	SkippedTags      Skipped
	SkippedManifests Skipped
	// Queued are the blobs that wait for garbage collection because of this. It
	// depends on other repositories: not for everyone.
	Queued Amount
}

// Outcome is that of deleting tags and manifests, of all that s has.
func (s *RetentionSnapshot) Outcome(tags []TagBinding, manifests []ManifestRecord) RetentionOutcome {
	out := RetentionOutcome{Tags: int64(len(tags)), Manifests: int64(len(manifests))}
	leftTags, leftManifests := map[string]bool{}, map[string]bool{}
	for _, t := range s.Tags {
		leftTags[t.Name] = true
	}
	for _, m := range s.Manifests {
		leftManifests[string(m.Digest)] = true
	}
	for _, t := range tags {
		delete(leftTags, t.Name)
	}
	for _, m := range manifests {
		delete(leftManifests, string(m.Digest))
		out.ManifestBytes += m.Size
	}
	out.SkippedTags, out.SkippedManifests = skipped(leftTags), skipped(leftManifests)
	return out
}

// PrunedBatch is one step of an automatic run.
type PrunedBatch struct {
	RetentionOutcome
	Policy RetentionPolicy
	Cutoff time.Time
	First  []string // some of the tags that were deleted
	More   bool     // whether there is more to delete
}

// RepositoryUse is what a repository uses.
type RepositoryUse struct {
	Breakdown
	Policy RetentionPolicy
	Used   int64 // as the quota counts it
	// Reclaimable is nil unless it was asked for and the rule has a criterion. It
	// depends on other repositories.
	Reclaimable *int64
}

// StorageUse is what the whole service stores.
type StorageUse struct {
	Repositories []ImageRepository
	// PendingRemoval are the bytes of deleted blobs that may still be stored, or
	// nil if that is unknown.
	PendingRemoval *int64
}

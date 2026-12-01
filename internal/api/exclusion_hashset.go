package api

import (
	"sort"
	"strings"
)

// emailHashSet is a compact, read-only set of normalised email addresses used
// for exclusion-segment membership in the planner.
//
// Why (2026-12-01 OOM): the planner loaded every exclusion segment into a
// map[string]bool per finalize. KUMO-UNOPENED-5 reached 7.8M members, so each
// load held ~1 GB of strings + map buckets, and the 4 audience workers
// (AUDIENCE_WORKER_COUNT) finalizing Kumo cells concurrently pushed
// ignite-server past its task memory (heap profile 04:15 MT: 1.69 GB inuse
// under loadExclusionSegmentEmails, 3.06 GB total; exit 137 three times
// 03:16–04:04 MT).
//
// The set stores a 64-bit FNV-1a hash per address in a sorted []uint64:
// 8 bytes per member (7.8M members ≈ 62 MB). A hash collision can only make
// Has() report true for an address that is not a member, i.e. it can only
// EXCLUDE an extra recipient — it can never let an excluded recipient
// through. With n = 8M members the chance a given non-member collides is
// n/2^64 ≈ 4e-13, so the practical effect is nil and the failure mode is safe.
type emailHashSet struct {
	h      []uint64
	sorted bool
}

// normaliseExclusionEmail is the single normalisation used both when loading
// and when looking up (lower-case, trimmed) — it must match qualifyEmail.
func normaliseExclusionEmail(e string) string {
	return strings.ToLower(strings.TrimSpace(e))
}

func hashEmail(normalised string) uint64 {
	// FNV-1a 64, inline so it allocates nothing.
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(normalised); i++ {
		h ^= uint64(normalised[i])
		h *= prime64
	}
	return h
}

// add inserts an already-normalised, non-empty address.
func (s *emailHashSet) add(normalised string) {
	s.h = append(s.h, hashEmail(normalised))
	s.sorted = false
}

// freeze sorts and de-duplicates; call once after loading, before Has.
func (s *emailHashSet) freeze() {
	if len(s.h) == 0 {
		s.sorted = true
		return
	}
	sort.Slice(s.h, func(i, j int) bool { return s.h[i] < s.h[j] })
	out := s.h[:1]
	for _, v := range s.h[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	// Release the slack so a large load does not keep its growth headroom.
	s.h = append([]uint64(nil), out...)
	s.sorted = true
}

// Len is the number of distinct hashes held.
func (s *emailHashSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.h)
}

// Has reports whether the already-normalised address is a member. A nil or
// empty set has no members.
func (s *emailHashSet) Has(normalised string) bool {
	if s == nil || len(s.h) == 0 || normalised == "" {
		return false
	}
	if !s.sorted {
		s.freeze()
	}
	v := hashEmail(normalised)
	i := sort.Search(len(s.h), func(i int) bool { return s.h[i] >= v })
	return i < len(s.h) && s.h[i] == v
}

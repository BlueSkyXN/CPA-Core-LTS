package usage

import (
	"container/heap"
	"errors"
	"slices"
	"sort"
	"time"
)

// Track only the head of each nonempty bucket. The existing per-model slices
// already order records by ingestion sequence, including out-of-order events.
type detailHeads []*modelStats

func (h detailHeads) Len() int { return len(h) }
func (h detailHeads) Less(i, j int) bool {
	return h[i].Details[0].querySequence < h[j].Details[0].querySequence
}
func (h detailHeads) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *detailHeads) Push(x any)   { *h = append(*h, x.(*modelStats)) }
func (h *detailHeads) Pop() any {
	a := *h
	i := len(a) - 1
	x := a[i]
	a[i] = nil
	*h = a[:i]
	return x
}

type detailRetention struct {
	limit, count  int
	heads         detailHeads
	evicted       uint64
	latestEvicted time.Time
}

// SetDetailLimit changes the global cap. A zero limit keeps all subsequent
// details; it cannot restore rows that were previously evicted.
func (s *RequestStatistics) SetDetailLimit(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &s.retention
	if limit < 0 || limit == r.limit {
		return
	}
	if limit == 0 {
		r.limit = 0
		r.count = 0
		r.heads = nil
		return
	}
	if r.limit == 0 {
		for _, api := range s.apis {
			for _, m := range api.Models {
				if n := len(m.Details); n > 0 {
					m.detailAllocation = cap(m.Details)
					r.heads = append(r.heads, m)
					r.count += n
				}
			}
		}
		heap.Init(&r.heads)
	}
	r.limit = limit
	r.trim()
}

func (r *detailRetention) appended(m *modelStats) {
	r.count++
	if len(m.Details) == 1 {
		heap.Push(&r.heads, m)
	}
	r.trim()
}

func (r *detailRetention) trim() {
	for r.count > r.limit {
		m := r.heads[0]
		d := m.Details[0]
		if r.evicted == 0 || d.Timestamp.After(r.latestEvicted) {
			r.latestEvicted = d.Timestamp
		}
		r.evicted++
		r.count--
		m.Details[0] = RequestDetail{}
		m.Details = m.Details[1:]
		if len(m.Details) == 0 {
			m.Details = nil
			m.detailAllocation = 0
			heap.Pop(&r.heads)
		} else {
			// A cold bucket can shrink for a long time without receiving another append.
			// Release a disproportionately large backing array, not just its pointers.
			if len(m.Details) <= m.detailAllocation/4 {
				m.Details = slices.Clone(m.Details)
				m.detailAllocation = cap(m.Details)
			}
			heap.Fix(&r.heads, 0)
		}
	}
}

// ExportSnapshot returns a restorable v3 snapshot. Once details have been
// pruned, its aggregates describe exactly the rows a fresh import will recover.
func (s *RequestStatistics) ExportSnapshot() (StatisticsSnapshot, uint64) {
	return s.exportSnapshot(true)
}

// ExportSnapshotReadOnly returns a consistent point-in-time v3 snapshot for
// read-only serialization. Callers must not mutate pointer subfields of the
// returned RequestDetail elements.
func (s *RequestStatistics) ExportSnapshotReadOnly() (StatisticsSnapshot, uint64) {
	return s.exportSnapshot(false)
}

func (s *RequestStatistics) exportSnapshot(deepClone bool) (StatisticsSnapshot, uint64) {
	snap, evicted := s.snapshotWithEvictions(deepClone)
	if evicted == 0 {
		return snap, 0
	}
	snap.TotalRequests, snap.SuccessCount, snap.FailureCount, snap.TotalTokens = 0, 0, 0, 0
	clear(snap.RequestsByDay)
	clear(snap.RequestsByHour)
	clear(snap.TokensByDay)
	clear(snap.TokensByHour)
	var cachedDay dayStringCache
	for key, api := range snap.APIs {
		api.TotalRequests, api.TotalTokens = 0, 0
		for name, m := range api.Models {
			if len(m.Details) == 0 {
				delete(api.Models, name)
				continue
			}
			m.TotalRequests = int64(len(m.Details))
			m.TotalTokens = 0
			for i := range m.Details {
				d := &m.Details[i]
				n := d.Tokens.TotalTokens
				day := cachedDay.format(d.Timestamp)
				hour := formatHour(d.Timestamp.Hour())
				if d.Failed {
					snap.FailureCount++
				} else {
					snap.SuccessCount++
				}
				snap.RequestsByDay[day]++
				snap.RequestsByHour[hour]++
				snap.TokensByDay[day] += n
				snap.TokensByHour[hour] += n
				m.TotalTokens += n
			}
			api.TotalTokens += m.TotalTokens
			api.TotalRequests += m.TotalRequests
			api.Models[name] = m
		}
		if len(api.Models) == 0 {
			delete(snap.APIs, key)
			continue
		}
		snap.APIs[key] = api
		snap.TotalRequests += api.TotalRequests
		snap.TotalTokens += api.TotalTokens
	}
	return snap, evicted
}

// The timestamp is part of dedupKey. Remembering the latest evicted timestamp
// lets us prove a new row cannot be a duplicate without an unbounded ID set.
var ErrUsageImportEvicted = errors.New("import overlaps evicted usage details; restore into a fresh instance to avoid double counting")

func (r *detailRetention) prepareImport(rows []mergeCandidate) error {
	if r.evicted != 0 {
		for _, c := range rows {
			if !c.detail.Timestamp.After(r.latestEvicted) {
				return ErrUsageImportEvicted
			}
		}
	}
	if r.limit > 0 {
		// Snapshot maps have no cross-bucket insertion order. Use chronological
		// order with stable tie breaks so capped restores have reproducible tails.
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if !a.detail.Timestamp.Equal(b.detail.Timestamp) {
				return a.detail.Timestamp.Before(b.detail.Timestamp)
			}
			if a.apiName != b.apiName {
				return a.apiName < b.apiName
			}
			return a.modelName < b.modelName
		})
	}
	return nil
}

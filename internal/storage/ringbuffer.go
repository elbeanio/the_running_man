package storage

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/elbeanio/the_running_man/internal/parser"
)

// RingBuffer stores log entries with size and time limits
type RingBuffer struct {
	mu      sync.RWMutex
	entries []*parser.LogEntry

	// received is when each entry arrived, index-aligned with entries.
	//
	// Retention is decided on this, not on entry.Timestamp. The reported
	// timestamp is whatever the sender said -- an OTLP client picks its own --
	// so the entries are not in timestamp order, and eviction stops at the first
	// entry that is not old. One record from a client an hour fast froze
	// retention for everything behind it for that hour; one from a client
	// running slow was discarded the moment the next entry arrived. Arrival
	// order is monotonic by construction, which is what a stop-at-first-young
	// eviction needs. Timestamp still drives display and the `since` filter.
	received []time.Time

	maxSize     int
	maxAge      time.Duration
	currentSize int64
	maxBytes    int64
	startTime   time.Time
	// Trace index for fast lookup of logs by trace_id
	traceIndex map[string][]*parser.LogEntry
}

// NewRingBuffer creates a new ring buffer.
//
// A non-positive maxSize is degenerate but must not crash: make() panics with
// "makeslice: cap out of range" on a negative capacity, so the initial
// allocation is clamped. Callers going through config never hit this
// (max_entries 0 maps to a default and negatives are rejected), but this
// constructor is exported.
func NewRingBuffer(maxSize int, maxAge time.Duration, maxBytes int64) *RingBuffer {
	initialCap := maxSize
	if initialCap < 0 {
		initialCap = 0
	}
	return &RingBuffer{
		entries:    make([]*parser.LogEntry, 0, initialCap),
		received:   make([]time.Time, 0, initialCap),
		maxSize:    maxSize,
		maxAge:     maxAge,
		maxBytes:   maxBytes,
		startTime:  time.Now(),
		traceIndex: make(map[string][]*parser.LogEntry),
	}
}

// Append adds a new log entry to the buffer
func (rb *RingBuffer) Append(entry *parser.LogEntry) {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	entrySize := int64(len(entry.Raw))

	// Evict old entries if needed
	rb.evictIfNeeded(entrySize)

	// Add the new entry
	rb.entries = append(rb.entries, entry)
	rb.received = append(rb.received, time.Now())
	rb.currentSize += entrySize

	// Update trace index if entry has a trace_id
	if entry.TraceID != "" {
		rb.traceIndex[entry.TraceID] = append(rb.traceIndex[entry.TraceID], entry)
	}
}

// evictIfNeeded removes old entries to make room for new ones
func (rb *RingBuffer) evictIfNeeded(newEntrySize int64) {
	// Age, by when each entry arrived.
	cutoffTime := time.Now().Add(-rb.maxAge)
	for len(rb.entries) > 0 && rb.received[0].Before(cutoffTime) {
		rb.evictOldest()
	}

	// Size.
	for len(rb.entries) > 0 && rb.currentSize+newEntrySize > rb.maxBytes {
		rb.evictOldest()
	}

	// Count.
	//
	// The len > 0 guard matters: without it, a maxSize of 0 or less makes the
	// condition permanently true and rb.entries[0] panics on an empty slice.
	// Config maps max_entries 0 to a default so the normal path cannot reach it,
	// but NewRingBuffer is exported and the guard is free.
	for len(rb.entries) > 0 && len(rb.entries) >= rb.maxSize {
		rb.evictOldest()
	}
}

// evictOldest removes the oldest entry, keeping the size, the trace index and
// the arrival times in step.
func (rb *RingBuffer) evictOldest() {
	removed := rb.entries[0]

	// Cleared before reslicing. Reslicing alone leaves the pointer in the
	// backing array's prefix, so the entry stays reachable -- and its memory
	// held -- until append next reallocates, which at this size can be a
	// quarter of the buffer again on top of max_bytes.
	rb.entries[0] = nil
	rb.entries = rb.entries[1:]
	rb.received = rb.received[1:]

	rb.currentSize -= int64(len(removed.Raw))
	if removed.TraceID != "" {
		rb.removeFromTraceIndex(removed.TraceID, removed)
	}
}

// Query retrieves log entries matching the given filters
func (rb *RingBuffer) Query(filters QueryFilters) []*parser.LogEntry {
	rb.mu.RLock()
	defer rb.mu.RUnlock()

	// Non-nil, so an empty result serialises as [] rather than null:
	// `jq '.errors[]'` fails on null, and every documented example assumes an
	// array.
	result := []*parser.LogEntry{}
	cutoffTime := time.Now().Add(-filters.Since)

	for _, entry := range rb.entries {
		// Filter by time
		if filters.Since > 0 && entry.Timestamp.Before(cutoffTime) {
			continue
		}

		// Filter by level
		if len(filters.Levels) > 0 {
			found := false
			for _, level := range filters.Levels {
				if entry.Level == level {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}

		// Filter by source (supports glob patterns)
		if len(filters.Sources) > 0 {
			found := false
			for _, source := range filters.Sources {
				// Try exact match first (faster)
				if entry.Source == source {
					found = true
					break
				}
				// Try glob pattern match
				matched, err := filepath.Match(source, entry.Source)
				if err == nil && matched {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}

		// Filter by exclude patterns (supports glob)
		if len(filters.Exclude) > 0 {
			excluded := false
			for _, pattern := range filters.Exclude {
				// Try exact match first (faster)
				if entry.Source == pattern {
					excluded = true
					break
				}
				// Try glob pattern match
				matched, err := filepath.Match(pattern, entry.Source)
				if err == nil && matched {
					excluded = true
					break
				}
			}
			if excluded {
				continue
			}
		}

		// Filter by content
		if filters.Contains != "" {
			if !strings.Contains(entry.Message, filters.Contains) &&
				!strings.Contains(entry.Raw, filters.Contains) {
				continue
			}
		}

		// Filter errors only
		if filters.ErrorsOnly && entry.Level != parser.LevelError {
			continue
		}

		result = append(result, entry)
	}

	// Apply the limit last, keeping the most recent matches. Filtering first and
	// trimming after is what makes "the last 50 errors" mean what a caller
	// expects, rather than "errors among the last 50 entries".
	if filters.Limit > 0 && len(result) > filters.Limit {
		result = result[len(result)-filters.Limit:]
	}

	return result
}

// Stats returns statistics about the buffer
func (rb *RingBuffer) Stats() BufferStats {
	rb.mu.RLock()
	defer rb.mu.RUnlock()

	return BufferStats{
		TotalEntries: len(rb.entries),
		TotalBytes:   rb.currentSize,
		OldestEntry:  rb.oldestEntry(),
		NewestEntry:  rb.newestEntry(),
		Uptime:       time.Since(rb.startTime),
		MaxEntries:   rb.maxSize,
		MaxBytes:     rb.maxBytes,
		MaxAge:       rb.maxAge,
	}
}

// SourceInfo contains information about a log source
type SourceType string

const (
	SourceTypeProcess SourceType = "process"
	// SourceTypeContainer is a container's output, from whichever container
	// runtime. It was "docker" until podman became a runtime.
	SourceTypeContainer SourceType = "container"
	SourceTypeSystem    SourceType = "system" // running-man itself
	SourceTypeTraces    SourceType = "traces"
	// SourceTypeOTLP is a log record POSTed to the OTLP receiver's /v1/logs
	// rather than captured from a process we started -- typically a browser,
	// which has no stdout. Its name and timestamp come from the sender, so an
	// otlp entry is not evidence of its own origin.
	SourceTypeOTLP SourceType = "otlp"
)

type SourceInfo struct {
	Name       string     `json:"name"`
	Type       SourceType `json:"type"`
	EntryCount int        `json:"entry_count"`
	LastSeen   time.Time  `json:"last_seen"`
}

// GetSources returns all unique sources with their statistics
func (rb *RingBuffer) GetSources() []SourceInfo {
	rb.mu.RLock()
	defer rb.mu.RUnlock()

	sourceMap := make(map[string]*SourceInfo)

	for _, entry := range rb.entries {
		if info, exists := sourceMap[entry.Source]; exists {
			info.EntryCount++
			if entry.Timestamp.After(info.LastSeen) {
				info.LastSeen = entry.Timestamp
			}
		} else {
			// Determine source type
			sourceType := SourceTypeProcess // default
			if entry.SourceType != "" {
				// Use the source type from log entry
				sourceType = SourceType(entry.SourceType)
			} else if entry.Source == "running-man" {
				sourceType = SourceTypeSystem
			} else if entry.Source == "Traces" {
				sourceType = SourceTypeTraces
			}

			sourceMap[entry.Source] = &SourceInfo{
				Name:       entry.Source,
				Type:       sourceType,
				EntryCount: 1,
				LastSeen:   entry.Timestamp,
			}
		}
	}

	// Convert map to slice, in name order: map order differed on every call.
	sources := make([]SourceInfo, 0, len(sourceMap))
	for _, info := range sourceMap {
		sources = append(sources, *info)
	}
	slices.SortFunc(sources, func(a, b SourceInfo) int { return strings.Compare(a.Name, b.Name) })

	return sources
}

func (rb *RingBuffer) oldestEntry() time.Time {
	if len(rb.entries) == 0 {
		return time.Time{}
	}
	return rb.entries[0].Timestamp
}

func (rb *RingBuffer) newestEntry() time.Time {
	if len(rb.entries) == 0 {
		return time.Time{}
	}
	return rb.entries[len(rb.entries)-1].Timestamp
}

// removeFromTraceIndex removes a specific entry from the trace index
func (rb *RingBuffer) removeFromTraceIndex(traceID string, entry *parser.LogEntry) {
	if entries, exists := rb.traceIndex[traceID]; exists {
		// Find and remove the entry
		for i, e := range entries {
			if e == entry {
				if i == 0 {
					// Eviction is oldest-first, so this is the usual case.
					// Resliced rather than shifted: shifting made each eviction
					// from a busy trace cost the length of the trace. The slot
					// is cleared first so the evicted entry is not kept alive
					// by the backing array.
					entries[0] = nil
					rb.traceIndex[traceID] = entries[1:]
				} else {
					// slices.Delete also clears the vacated tail slot.
					rb.traceIndex[traceID] = slices.Delete(entries, i, i+1)
				}
				// If slice is empty, delete the traceID from map
				if len(rb.traceIndex[traceID]) == 0 {
					delete(rb.traceIndex, traceID)
				}
				break
			}
		}
	}
}

// GetLogsByTraceID returns all log entries for a specific trace ID
func (rb *RingBuffer) GetLogsByTraceID(traceID string) []*parser.LogEntry {
	rb.mu.RLock()
	defer rb.mu.RUnlock()

	if entries, exists := rb.traceIndex[traceID]; exists {
		// Return a copy to avoid concurrent modification issues
		result := make([]*parser.LogEntry, len(entries))
		copy(result, entries)
		return result
	}
	// Empty rather than nil, for the same reason as Query.
	return []*parser.LogEntry{}
}

// QueryFilters specifies which logs to retrieve
type QueryFilters struct {
	Since      time.Duration
	Levels     []parser.LogLevel
	Sources    []string // Supports glob patterns (e.g., "python-*")
	Exclude    []string // Exclude patterns (supports glob)
	Contains   string
	ErrorsOnly bool

	// Limit caps the number of entries returned, keeping the MOST RECENT ones.
	// Zero or negative means no limit.
	//
	// Truncating to the oldest entries would be useless for debugging, which is
	// why this takes from the end.
	Limit int
}

// BufferStats contains statistics about the ring buffer
type BufferStats struct {
	TotalEntries int
	TotalBytes   int64
	OldestEntry  time.Time
	NewestEntry  time.Time
	Uptime       time.Duration
	MaxEntries   int
	MaxBytes     int64
	MaxAge       time.Duration
}

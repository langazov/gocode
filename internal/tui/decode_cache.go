package tui

import (
	"encoding/json"
	"hash/fnv"
	"sync"
	"unsafe"

	"github.com/langazov/gocode-go/internal/tui/client"
)

// Work derived from a message's raw data, remembered by the data's identity.
//
// A frame reads the same messages many times: renderSignature hashes each
// visible one to see whether its cached block is still good, the footer and
// sidebar decode the last assistant message for its token counts, and the
// task rows decode every assistant message looking for child sessions. All of
// that reran on every frame — every spinner tick and keystroke — over
// messages that had not changed, and a message can be megabytes: a tool
// result, or a user message with a pasted image inline.
//
// Message data is never modified once received, and the client reuses the
// same bytes across timeline reads for a message the server reported as
// unchanged (client.Messages). So the address and length of the slice
// identify its content: equal identity means equal bytes, for as long as the
// cache holds the slice — which also keeps that memory from being reused.
type dataIdentity struct {
	first *byte
	size  int
}

type derivedData struct {
	hash       uint64
	hashed     bool
	assistant  client.AssistantData
	decodeErr  error
	decoded    bool
	retainedBy int // bytes this entry keeps alive
}

// derivedCacheBudget bounds the message bytes the cache keeps alive. Entries
// for superseded versions of a message are only dropped when the cache is, so
// the budget is what stops a long session from pinning every version of a
// growing response.
const derivedCacheBudget = 32 << 20

var derived = struct {
	sync.Mutex
	entries  map[dataIdentity]*derivedData
	retained int
}{entries: map[dataIdentity]*derivedData{}}

// derivedFor returns the cache entry for data, with the lock held. Callers
// unlock. Empty data has no identity and gets a throwaway entry.
func derivedFor(data json.RawMessage) *derivedData {
	derived.Lock()
	if len(data) == 0 {
		return &derivedData{}
	}
	key := dataIdentity{first: unsafe.SliceData(data), size: len(data)}
	entry, ok := derived.entries[key]
	if !ok {
		if derived.retained+len(data) > derivedCacheBudget {
			derived.entries = map[dataIdentity]*derivedData{}
			derived.retained = 0
		}
		entry = &derivedData{retainedBy: len(data)}
		derived.entries[key] = entry
		derived.retained += len(data)
	}
	return entry
}

// decodeAssistant is client.DecodeAssistant, memoized. The result is shared
// between callers and must be treated as read-only.
func decodeAssistant(data json.RawMessage) (client.AssistantData, error) {
	entry := derivedFor(data)
	defer derived.Unlock()
	if !entry.decoded {
		entry.assistant, entry.decodeErr = client.DecodeAssistant(data)
		entry.decoded = true
	}
	return entry.assistant, entry.decodeErr
}

// dataHash is the FNV-1a hash of data, memoized.
func dataHash(data json.RawMessage) uint64 {
	entry := derivedFor(data)
	defer derived.Unlock()
	if !entry.hashed {
		h := fnv.New64a()
		h.Write(data)
		entry.hash, entry.hashed = h.Sum64(), true
	}
	return entry.hash
}

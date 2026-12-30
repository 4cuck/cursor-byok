package modeladapter

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cursor/gen/agentv1"
	"cursor/internal/appdata"
	"google.golang.org/protobuf/proto"
)

func resetCursorAgentMemoryForTest() {
	FlushCursorAccountDiskWrites()
	cursorAgentMemory.mu.Lock()
	cursorAgentMemory.states = map[string]*agentv1.ConversationStateStructure{}
	cursorAgentMemory.stateHasMissing = map[string]bool{}
	cursorAgentMemory.stateGen = map[string]uint64{}
	cursorAgentMemory.turnStates = map[string]map[int64]*agentv1.ConversationStateStructure{}
	cursorAgentMemory.blobs = map[string]*list.Element{}
	cursorAgentMemory.blobLRU = list.New()
	cursorAgentMemory.blobBytes = 0
	cursorAgentMemory.blobMeta = map[string]cursorCachedBlobMeta{}
	cursorAgentMemory.blobMetaOrder = nil
	cursorAgentMemory.persistedBlobKey = map[string]struct{}{}
	cursorAgentMemory.mu.Unlock()
}

func TestCursorAccountMemoryShardedAndLegacyFallbackAndLRU(t *testing.T) {
	t.Setenv(appdata.RootDirEnvVar, t.TempDir())
	prevMax := cursorAgentMemory.maxBlobBytes
	prevAsync := cursorAgentMemory.asyncDiskWrite
	resetCursorAgentMemoryForTest()
	t.Cleanup(func() {
		resetCursorAgentMemoryForTest()
		ConfigureCursorAccountMemory(prevMax, prevAsync)
	})

	// 1. Legacy flat blob file is still readable seamlessly.
	legacyData := []byte(`{"role":"user","content":"legacy flat blob"}`)
	legacySum := sha256.Sum256(legacyData)
	legacyKey := hex.EncodeToString(legacySum[:])
	legacyPath := cursorAccountBlobPath(legacyKey)
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	if err := os.WriteFile(legacyPath, legacyData, 0o600); err != nil {
		t.Fatalf("write legacy blob: %v", err)
	}
	gotLegacy, ok := cursorAccountBlob(legacySum[:])
	if !ok || string(gotLegacy) != string(legacyData) {
		t.Fatalf("legacy blob read = (%q, %v), want %q", string(gotLegacy), ok, string(legacyData))
	}

	// 2. Async sharded write persists under <2hex>/<key> and reloads after LRU eviction.
	ConfigureCursorAccountMemory(cursorAccountMinBlobCacheBytes, true)
	shardedData := []byte(`{"role":"assistant","content":"sharded async blob"}`)
	shardedSum := sha256.Sum256(shardedData)
	shardedKey := hex.EncodeToString(shardedSum[:])
	cursorAccountRememberBlob(shardedSum[:], shardedData)
	FlushCursorAccountDiskWrites()

	shardedPath := cursorAccountBlobShardedPath(shardedKey)
	if _, err := os.Stat(shardedPath); err != nil {
		t.Fatalf("expected sharded blob at %s: %v", shardedPath, err)
	}

	// Evict from memory and verify transparent reload from sharded disk file.
	cursorAgentMemory.mu.Lock()
	if elem, exists := cursorAgentMemory.blobs[shardedKey]; exists {
		cursorAgentMemory.blobLRU.Remove(elem)
		delete(cursorAgentMemory.blobs, shardedKey)
		cursorAgentMemory.blobBytes -= int64(len(shardedData))
	}
	cursorAgentMemory.mu.Unlock()

	reloaded, ok := cursorAccountBlob(shardedSum[:])
	if !ok || string(reloaded) != string(shardedData) {
		t.Fatalf("reloaded sharded blob = (%q, %v), want %q", string(reloaded), ok, string(shardedData))
	}
}

func TestPruneCursorBlobCacheProtectsReferencedAndRemovesOldOrphans(t *testing.T) {
	t.Setenv(appdata.RootDirEnvVar, t.TempDir())
	prevMax := cursorAgentMemory.maxBlobBytes
	prevAsync := cursorAgentMemory.asyncDiskWrite
	resetCursorAgentMemoryForTest()
	ConfigureCursorAccountMemory(cursorAccountDefaultBlobCacheBytes, false)
	t.Cleanup(func() {
		resetCursorAgentMemoryForTest()
		ConfigureCursorAccountMemory(prevMax, prevAsync)
	})

	// Create referenced root message blob, nested turn/step blobs, a recent orphan, and an old orphan.
	rootMsg := []byte(`{"role":"user","content":"important context"}`)
	rootID := sha256.Sum256(rootMsg)
	stepMsg := []byte(`step-blob-bytes`)
	stepID := sha256.Sum256(stepMsg)
	turnBytes, err := proto.Marshal(&agentv1.ConversationTurnStructure{
		Turn: &agentv1.ConversationTurnStructure_AgentConversationTurn{
			AgentConversationTurn: &agentv1.AgentConversationTurnStructure{
				UserMessage: rootID[:],
				Steps:       [][]byte{stepID[:]},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal turn: %v", err)
	}
	turnID := sha256.Sum256(turnBytes)

	cursorAccountRememberBlob(rootID[:], rootMsg)
	cursorAccountRememberBlob(stepID[:], stepMsg)
	cursorAccountRememberBlob(turnID[:], turnBytes)

	state := &agentv1.ConversationStateStructure{
		Mode:                   agentv1.AgentMode_AGENT_MODE_AGENT.Enum(),
		RootPromptMessagesJson: [][]byte{rootID[:]},
		Turns:                  [][]byte{turnID[:]},
		TokenDetails:           &agentv1.ConversationTokenDetails{UsedTokens: 12345},
	}
	cursorAccountRememberState("conv-protected", state)
	if got := CursorAccountUsedTokens("conv-protected"); got != 12345 {
		t.Fatalf("CursorAccountUsedTokens = %d, want 12345", got)
	}

	// Write two unreferenced orphan blobs directly on disk (one old, one recent).
	oldOrphan := []byte("old-orphan-payload-12345")
	oldOrphanSum := sha256.Sum256(oldOrphan)
	oldOrphanPath := cursorAccountBlobPath(hex.EncodeToString(oldOrphanSum[:]))
	if err := os.MkdirAll(filepath.Dir(oldOrphanPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(oldOrphanPath, oldOrphan, 0o600); err != nil {
		t.Fatalf("write old orphan: %v", err)
	}
	tenDaysAgo := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(oldOrphanPath, tenDaysAgo, tenDaysAgo); err != nil {
		t.Fatalf("chtimes old orphan: %v", err)
	}

	freshOrphan := []byte("fresh-orphan-payload")
	freshOrphanSum := sha256.Sum256(freshOrphan)
	freshOrphanPath := cursorAccountBlobShardedPath(hex.EncodeToString(freshOrphanSum[:]))
	if err := os.MkdirAll(filepath.Dir(freshOrphanPath), 0o755); err != nil {
		t.Fatalf("mkdir sharded: %v", err)
	}
	if err := os.WriteFile(freshOrphanPath, freshOrphan, 0o600); err != nil {
		t.Fatalf("write fresh orphan: %v", err)
	}

	// Drop in-memory caches so protection must be proved purely from persisted cursor-agent-state.bin.
	resetCursorAgentMemoryForTest()

	statsBefore, err := GetCursorBlobCacheStats()
	if err != nil {
		t.Fatalf("GetCursorBlobCacheStats() error = %v", err)
	}
	if statsBefore.FileCount != 5 {
		t.Fatalf("FileCount before prune = %d, want 5", statsBefore.FileCount)
	}

	// Prune older than 7 days: removes ONLY oldOrphan; keeps freshOrphan + 3 referenced blobs.
	res7, err := PruneCursorBlobCache(7)
	if err != nil {
		t.Fatalf("PruneCursorBlobCache(7) error = %v", err)
	}
	if res7.DeletedFiles != 1 || res7.RemainingFiles != 4 {
		t.Fatalf("PruneCursorBlobCache(7) = %+v, want deleted=1 remaining=4", res7)
	}
	if _, err := os.Stat(oldOrphanPath); !os.IsNotExist(err) {
		t.Fatalf("old orphan should have been deleted")
	}
	if _, err := os.Stat(freshOrphanPath); err != nil {
		t.Fatalf("fresh orphan should still exist: %v", err)
	}

	// Prune all unreferenced (olderThanDays = 0): removes freshOrphan, STILL protects all 3 referenced blobs (including nested stepID!).
	resAll, err := PruneCursorBlobCache(0)
	if err != nil {
		t.Fatalf("PruneCursorBlobCache(0) error = %v", err)
	}
	if resAll.DeletedFiles != 1 || resAll.RemainingFiles != 3 {
		t.Fatalf("PruneCursorBlobCache(0) = %+v, want deleted=1 remaining=3", resAll)
	}
	for name, id := range map[string][]byte{"root": rootID[:], "turn": turnID[:], "step": stepID[:]} {
		if _, ok := cursorAccountBlob(id); !ok {
			t.Fatalf("protected %s blob was unexpectedly deleted", name)
		}
	}
}

package modeladapter

import (
	"bytes"
	"container/list"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cursor/gen/agentv1"
	"cursor/internal/appdata"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	cursorAccountMaxTurnSnapshots        = 20
	cursorAccountDefaultBlobCacheBytes   = 128 * 1024 * 1024
	cursorAccountMinBlobCacheBytes       = 16 * 1024 * 1024
	cursorAccountMaxBlobMetaCacheEntries = 32768
	cursorAccountDiskWriteQueueCapacity  = 2048
)

type cursorBlobLRUEntry struct {
	key  string
	data []byte
}

type cursorCachedBlobMeta struct {
	role       string
	empty      bool
	isUserInfo bool
	isSummary  bool
	parsed     bool
}

type cursorAccountDiskJobKind int

const (
	cursorAccountDiskJobBlob cursorAccountDiskJobKind = iota
	cursorAccountDiskJobState
)

type cursorAccountDiskJob struct {
	kind   cursorAccountDiskJobKind
	convID string
	gen    uint64
	path   string
	data   []byte
}

// The IDE agent does not replay memory by pasting earlier turns into the next
// user message. The server streams conversationCheckpointUpdate, the client
// stores that state and every KV blob, and the next run sends the checkpoint
// back as conversation_state with only the new user message.
type cursorAccountMemory struct {
	mu               sync.Mutex
	states           map[string]*agentv1.ConversationStateStructure
	stateHasMissing  map[string]bool
	stateGen         map[string]uint64
	turnStates       map[string]map[int64]*agentv1.ConversationStateStructure
	blobs            map[string]*list.Element
	blobLRU          *list.List
	blobBytes        int64
	maxBlobBytes     int64
	asyncDiskWrite   bool
	blobMeta         map[string]cursorCachedBlobMeta
	blobMetaOrder    []string
	persistedBlobKey map[string]struct{}

	stateDiskMu sync.Mutex

	diskOnce   sync.Once
	diskCh     chan cursorAccountDiskJob
	diskIdleMu sync.Mutex
	diskWG     sync.WaitGroup
}

func newCursorAccountMemory() *cursorAccountMemory {
	return &cursorAccountMemory{
		states:           map[string]*agentv1.ConversationStateStructure{},
		stateHasMissing:  map[string]bool{},
		stateGen:         map[string]uint64{},
		turnStates:       map[string]map[int64]*agentv1.ConversationStateStructure{},
		blobs:            map[string]*list.Element{},
		blobLRU:          list.New(),
		maxBlobBytes:     cursorAccountDefaultBlobCacheBytes,
		asyncDiskWrite:   !testing.Testing(),
		blobMeta:         map[string]cursorCachedBlobMeta{},
		persistedBlobKey: map[string]struct{}{},
	}
}

var cursorAgentMemory = newCursorAccountMemory()

// ConfigureCursorAccountMemory updates the in-memory Cursor KV blob LRU cap
// and asynchronous disk write toggle (hot-reloaded from user config).
func ConfigureCursorAccountMemory(maxBlobCacheBytes int64, asyncDiskWrite bool) {
	if maxBlobCacheBytes <= 0 {
		maxBlobCacheBytes = cursorAccountDefaultBlobCacheBytes
	} else if maxBlobCacheBytes < cursorAccountMinBlobCacheBytes {
		maxBlobCacheBytes = cursorAccountMinBlobCacheBytes
	}
	cursorAgentMemory.mu.Lock()
	cursorAgentMemory.maxBlobBytes = maxBlobCacheBytes
	cursorAgentMemory.asyncDiskWrite = asyncDiskWrite
	cursorAgentMemory.evictBlobsLocked()
	cursorAgentMemory.mu.Unlock()
}

// FlushCursorAccountDiskWrites waits for any queued asynchronous Cursor blob
// and checkpoint disk writes to complete (used on shutdown and in tests).
func FlushCursorAccountDiskWrites() {
	cursorAgentMemory.diskWG.Wait()
}

func (m *cursorAccountMemory) ensureDiskWorker() {
	m.diskOnce.Do(func() {
		m.diskCh = make(chan cursorAccountDiskJob, cursorAccountDiskWriteQueueCapacity)
		go func() {
			for job := range m.diskCh {
				m.executeDiskJob(job)
				m.diskWG.Done()
			}
		}()
	})
}

func (m *cursorAccountMemory) enqueueDiskJob(job cursorAccountDiskJob) {
	m.mu.Lock()
	async := m.asyncDiskWrite
	m.mu.Unlock()
	if !async {
		m.executeDiskJob(job)
		return
	}
	m.ensureDiskWorker()
	m.diskWG.Add(1)
	select {
	case m.diskCh <- job:
	default:
		// Queue saturated: write synchronously so no blob or checkpoint is ever dropped.
		m.executeDiskJob(job)
		m.diskWG.Done()
	}
}

func (m *cursorAccountMemory) executeDiskJob(job cursorAccountDiskJob) {
	if job.path == "" {
		return
	}
	switch job.kind {
	case cursorAccountDiskJobBlob:
		if info, err := os.Stat(job.path); err == nil && !info.IsDir() {
			return
		}
		if err := os.MkdirAll(filepath.Dir(job.path), 0o755); err != nil {
			return
		}
		_ = os.WriteFile(job.path, job.data, 0o600)
	case cursorAccountDiskJobState:
		m.stateDiskMu.Lock()
		defer m.stateDiskMu.Unlock()
		m.mu.Lock()
		currentGen := m.stateGen[job.convID]
		m.mu.Unlock()
		if currentGen != job.gen {
			// A newer checkpoint or ClearCursorAccountState superseded this write.
			return
		}
		if err := os.MkdirAll(filepath.Dir(job.path), 0o755); err != nil {
			return
		}
		_ = os.WriteFile(job.path, job.data, 0o600)
	}
}

func (m *cursorAccountMemory) evictBlobsLocked() {
	limit := m.maxBlobBytes
	if limit <= 0 {
		limit = cursorAccountDefaultBlobCacheBytes
	}
	for m.blobBytes > limit && m.blobLRU.Len() > 1 {
		elem := m.blobLRU.Back()
		if elem == nil {
			break
		}
		entry := elem.Value.(*cursorBlobLRUEntry)
		m.blobLRU.Remove(elem)
		delete(m.blobs, entry.key)
		m.blobBytes -= int64(len(entry.data))
	}
}

func (m *cursorAccountMemory) putBlobLocked(key string, data []byte) (alreadyCached bool) {
	if elem, ok := m.blobs[key]; ok {
		entry := elem.Value.(*cursorBlobLRUEntry)
		m.blobBytes += int64(len(data)) - int64(len(entry.data))
		entry.data = data
		m.blobLRU.MoveToFront(elem)
		m.evictBlobsLocked()
		return true
	}
	entry := &cursorBlobLRUEntry{key: key, data: data}
	elem := m.blobLRU.PushFront(entry)
	m.blobs[key] = elem
	m.blobBytes += int64(len(data))
	m.evictBlobsLocked()
	return false
}

func (m *cursorAccountMemory) getBlobLocked(key string) ([]byte, bool) {
	elem, ok := m.blobs[key]
	if !ok {
		return nil, false
	}
	m.blobLRU.MoveToFront(elem)
	entry := elem.Value.(*cursorBlobLRUEntry)
	return entry.data, true
}

func (m *cursorAccountMemory) getBlobMeta(key string) (cursorCachedBlobMeta, bool) {
	m.mu.Lock()
	meta, ok := m.blobMeta[key]
	m.mu.Unlock()
	return meta, ok
}

func (m *cursorAccountMemory) putBlobMeta(key string, meta cursorCachedBlobMeta) {
	m.mu.Lock()
	if _, exists := m.blobMeta[key]; !exists {
		m.blobMetaOrder = append(m.blobMetaOrder, key)
	}
	m.blobMeta[key] = meta
	for len(m.blobMetaOrder) > cursorAccountMaxBlobMetaCacheEntries {
		oldest := m.blobMetaOrder[0]
		m.blobMetaOrder = m.blobMetaOrder[1:]
		delete(m.blobMeta, oldest)
	}
	m.mu.Unlock()
}

var cursorAccountFrameNames []string

func cursorAccountResetFrameLog() {
	cursorAgentMemory.mu.Lock()
	cursorAccountFrameNames = nil
	cursorAgentMemory.mu.Unlock()
}

func cursorAccountFrameLog() []string {
	cursorAgentMemory.mu.Lock()
	defer cursorAgentMemory.mu.Unlock()
	return append([]string(nil), cursorAccountFrameNames...)
}

func cursorAccountNoteFrame(name string) {
	cursorAgentMemory.mu.Lock()
	if len(cursorAccountFrameNames) < 80 {
		cursorAccountFrameNames = append(cursorAccountFrameNames, name)
	}
	cursorAgentMemory.mu.Unlock()
}

func cursorAccountNoteFrameLazy(build func() string) {
	cursorAgentMemory.mu.Lock()
	room := len(cursorAccountFrameNames) < 80
	cursorAgentMemory.mu.Unlock()
	if !room || build == nil {
		return
	}
	cursorAccountNoteFrame(build())
}

func cursorAccountServerMessageKind(msg *agentv1.AgentServerMessage) string {
	if msg == nil {
		return "nil"
	}
	switch {
	case msg.GetConversationCheckpointUpdate() != nil:
		return "checkpoint"
	case msg.GetKvServerMessage() != nil:
		if set := msg.GetKvServerMessage().GetSetBlobArgs(); set != nil {
			mark := ""
			if cursorAccountStateFromBlob(set.GetBlobData()) != nil {
				mark = " state"
			}
			id := hex.EncodeToString(set.GetBlobId())
			if len(id) > 12 {
				id = id[:12]
			}
			return fmt.Sprintf("kv-set bytes=%d id=%s%s", len(set.GetBlobData()), id, mark)
		}
		if get := msg.GetKvServerMessage().GetGetBlobArgs(); get != nil {
			rawID := get.GetBlobId()
			id := hex.EncodeToString(rawID)
			if len(id) > 16 {
				id = id[:16]
			}
			_, ok := cursorAccountBlob(rawID)
			return fmt.Sprintf("kv-get len=%d %s hit=%t", len(rawID), id, ok)
		}
		return "kv"
	case msg.GetExecServerMessage() != nil:
		return "exec"
	case msg.GetExecServerControlMessage() != nil:
		return "exec-control"
	case msg.GetInteractionQuery() != nil:
		return "interaction-query"
	case msg.GetInteractionUpdate() != nil:
		update := msg.GetInteractionUpdate()
		switch {
		case update.GetTextDelta() != nil:
			return "text"
		case update.GetThinkingDelta() != nil:
			return "thinking"
		case update.GetTurnEnded() != nil:
			return "turn-ended"
		default:
			return "interaction-other"
		}
	default:
		unknown := len(msg.ProtoReflect().GetUnknown())
		if unknown > 0 {
			return fmt.Sprintf("unknown-bytes=%d", unknown)
		}
		return "empty"
	}
}

// HasCursorAccountState reports whether a non-empty upstream Cursor checkpoint
// exists for conversationID. Header-only pre-turn bootstrap stubs (0 turns and
// only system/<user_info> blobs) do not count as saved conversation memory.
func HasCursorAccountState(conversationID string) bool {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return false
	}
	cursorAgentMemory.mu.Lock()
	if state := cursorAgentMemory.states[conversationID]; state != nil {
		// States in cursorAgentMemory.states are guaranteed to satisfy
		// cursorAccountStateHasConversation when inserted.
		cursorAgentMemory.mu.Unlock()
		return true
	}
	cursorAgentMemory.mu.Unlock()
	state := cursorAccountLoadState(conversationID)
	return cursorAccountStateHasConversation(state)
}

// CursorAccountUsedTokens returns the upstream token count stored in the saved Cursor checkpoint.
func CursorAccountUsedTokens(conversationID string) uint32 {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return 0
	}
	cursorAgentMemory.mu.Lock()
	if state := cursorAgentMemory.states[conversationID]; state != nil {
		used := state.GetTokenDetails().GetUsedTokens()
		cursorAgentMemory.mu.Unlock()
		return used
	}
	cursorAgentMemory.mu.Unlock()
	state := cursorAccountLoadState(conversationID)
	if state == nil || state.GetTokenDetails() == nil {
		return 0
	}
	return state.GetTokenDetails().GetUsedTokens()
}

// CursorAccountTokenDetails returns a clone of the upstream token details stored in the saved Cursor checkpoint.
func CursorAccountTokenDetails(conversationID string) *agentv1.ConversationTokenDetails {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil
	}
	cursorAgentMemory.mu.Lock()
	if state := cursorAgentMemory.states[conversationID]; state != nil {
		details := state.GetTokenDetails()
		var cloned *agentv1.ConversationTokenDetails
		if details != nil {
			cloned, _ = proto.Clone(details).(*agentv1.ConversationTokenDetails)
		}
		cursorAgentMemory.mu.Unlock()
		return cloned
	}
	cursorAgentMemory.mu.Unlock()
	state := cursorAccountLoadState(conversationID)
	if state == nil || state.GetTokenDetails() == nil {
		return nil
	}
	cloned, _ := proto.Clone(state.GetTokenDetails()).(*agentv1.ConversationTokenDetails)
	return cloned
}

// ClearCursorAccountState deletes the cached and persisted upstream Cursor checkpoint for conversationID.
func ClearCursorAccountState(conversationID string) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return
	}
	cursorAgentMemory.stateDiskMu.Lock()
	defer cursorAgentMemory.stateDiskMu.Unlock()
	cursorAgentMemory.mu.Lock()
	delete(cursorAgentMemory.states, conversationID)
	delete(cursorAgentMemory.stateHasMissing, conversationID)
	cursorAgentMemory.stateGen[conversationID]++
	cursorAgentMemory.mu.Unlock()
	if path := cursorAccountStatePath(conversationID); path != "" {
		_ = os.Remove(path)
	}
}

// ClearCursorAccountStateAndSnapshots deletes both the active upstream Cursor
// checkpoint and all per-turn pre-turn snapshots for conversationID. Used when
// canonical history is rewritten (such as compaction) so a future rewind cannot
// restore a pre-compaction upstream checkpoint.
func ClearCursorAccountStateAndSnapshots(conversationID string) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return
	}
	ClearCursorAccountState(conversationID)
	cursorAgentMemory.mu.Lock()
	delete(cursorAgentMemory.turnStates, conversationID)
	cursorAgentMemory.mu.Unlock()
	if dir := cursorAccountTurnStatesDir(conversationID); dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// SnapshotCursorAccountStateBeforeTurn records the current valid upstream
// Cursor checkpoint right before turnSeq begins. If a snapshot for turnSeq
// already exists, it is preserved so repeated retries or model switches on the
// same failed/aborted turn always keep the original pre-turn checkpoint.
func SnapshotCursorAccountStateBeforeTurn(conversationID string, turnSeq int64) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" || turnSeq <= 0 {
		return
	}
	if existing := cursorAccountLoadTurnState(conversationID, turnSeq); cursorAccountStateHasConversation(existing) {
		return
	}
	state := cursorAccountLoadState(conversationID)
	if !cursorAccountStateHasConversation(state) {
		return
	}
	cloned, _ := proto.Clone(state).(*agentv1.ConversationStateStructure)
	if cloned == nil {
		return
	}
	cursorAgentMemory.mu.Lock()
	byTurn := cursorAgentMemory.turnStates[conversationID]
	if byTurn == nil {
		byTurn = map[int64]*agentv1.ConversationStateStructure{}
		cursorAgentMemory.turnStates[conversationID] = byTurn
	}
	byTurn[turnSeq] = cloned
	cursorAgentMemory.mu.Unlock()

	if path := cursorAccountTurnStatePath(conversationID, turnSeq); path != "" {
		if raw, err := proto.Marshal(cloned); err == nil {
			if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
				_ = os.WriteFile(path, raw, 0o600)
			}
		}
	}
	pruneCursorAccountTurnStates(conversationID, cursorAccountMaxTurnSnapshots)
}

// RestoreCursorAccountStateBeforeTurn rewinds the upstream Cursor checkpoint
// to the state recorded right before targetTurnSeq (matching Cursor IDE's
// per-bubble checkpoint restore on retry/edit/model switch). Future turn
// snapshots (> targetTurnSeq) are discarded. If a valid snapshot for
// targetTurnSeq exists, it becomes the active checkpoint (and the snapshot is
// kept for subsequent retries) and true is returned. Otherwise the active
// checkpoint is cleared and false is returned so the next Cursor call rebuilds
// RootPromptMessagesJson from canonical conversation history.
func RestoreCursorAccountStateBeforeTurn(conversationID string, targetTurnSeq int64) bool {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return false
	}
	deleteCursorAccountTurnStatesAfter(conversationID, targetTurnSeq)
	if targetTurnSeq > 0 {
		if snapshot := cursorAccountLoadTurnState(conversationID, targetTurnSeq); cursorAccountStateHasConversation(snapshot) {
			cursorAccountRememberState(conversationID, snapshot)
			return true
		}
	}
	deleteCursorAccountTurnState(conversationID, targetTurnSeq)
	ClearCursorAccountState(conversationID)
	return false
}

func cursorAccountLoadTurnState(conversationID string, turnSeq int64) *agentv1.ConversationStateStructure {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" || turnSeq <= 0 {
		return nil
	}
	cursorAgentMemory.mu.Lock()
	if byTurn := cursorAgentMemory.turnStates[conversationID]; byTurn != nil {
		if state := byTurn[turnSeq]; state != nil {
			cloned, _ := proto.Clone(state).(*agentv1.ConversationStateStructure)
			cursorAgentMemory.mu.Unlock()
			return cloned
		}
	}
	cursorAgentMemory.mu.Unlock()
	path := cursorAccountTurnStatePath(conversationID, turnSeq)
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	state := &agentv1.ConversationStateStructure{}
	if err := proto.Unmarshal(raw, state); err != nil {
		return nil
	}
	sanitizeCursorAccountState(state)
	if !cursorAccountStateHasConversation(state) {
		return nil
	}
	cloned, _ := proto.Clone(state).(*agentv1.ConversationStateStructure)
	if cloned == nil {
		return state
	}
	cursorAgentMemory.mu.Lock()
	byTurn := cursorAgentMemory.turnStates[conversationID]
	if byTurn == nil {
		byTurn = map[int64]*agentv1.ConversationStateStructure{}
		cursorAgentMemory.turnStates[conversationID] = byTurn
	}
	byTurn[turnSeq] = cloned
	cursorAgentMemory.mu.Unlock()
	out, _ := proto.Clone(cloned).(*agentv1.ConversationStateStructure)
	if out == nil {
		return cloned
	}
	return out
}

func deleteCursorAccountTurnState(conversationID string, turnSeq int64) {
	if conversationID == "" || turnSeq <= 0 {
		return
	}
	cursorAgentMemory.mu.Lock()
	if byTurn := cursorAgentMemory.turnStates[conversationID]; byTurn != nil {
		delete(byTurn, turnSeq)
		if len(byTurn) == 0 {
			delete(cursorAgentMemory.turnStates, conversationID)
		}
	}
	cursorAgentMemory.mu.Unlock()
	if path := cursorAccountTurnStatePath(conversationID, turnSeq); path != "" {
		_ = os.Remove(path)
	}
}

func deleteCursorAccountTurnStatesAfter(conversationID string, targetTurnSeq int64) {
	if conversationID == "" {
		return
	}
	cursorAgentMemory.mu.Lock()
	if byTurn := cursorAgentMemory.turnStates[conversationID]; byTurn != nil {
		for turn := range byTurn {
			if turn > targetTurnSeq {
				delete(byTurn, turn)
			}
		}
		if len(byTurn) == 0 {
			delete(cursorAgentMemory.turnStates, conversationID)
		}
	}
	cursorAgentMemory.mu.Unlock()
	dir := cursorAccountTurnStatesDir(conversationID)
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if turn, ok := parseCursorAccountTurnStateFilename(entry.Name()); ok && turn > targetTurnSeq {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func pruneCursorAccountTurnStates(conversationID string, maxKeep int) {
	if conversationID == "" || maxKeep <= 0 {
		return
	}
	turnsSet := map[int64]struct{}{}
	cursorAgentMemory.mu.Lock()
	if byTurn := cursorAgentMemory.turnStates[conversationID]; byTurn != nil {
		for turn := range byTurn {
			turnsSet[turn] = struct{}{}
		}
	}
	cursorAgentMemory.mu.Unlock()
	dir := cursorAccountTurnStatesDir(conversationID)
	if dir != "" {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				if turn, ok := parseCursorAccountTurnStateFilename(entry.Name()); ok {
					turnsSet[turn] = struct{}{}
				}
			}
		}
	}
	if len(turnsSet) <= maxKeep {
		return
	}
	turns := make([]int64, 0, len(turnsSet))
	for turn := range turnsSet {
		turns = append(turns, turn)
	}
	sort.Slice(turns, func(i, j int) bool { return turns[i] < turns[j] })
	for _, turn := range turns[:len(turns)-maxKeep] {
		deleteCursorAccountTurnState(conversationID, turn)
	}
}

func cursorAccountRememberState(conversationID string, state *agentv1.ConversationStateStructure) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" || state == nil {
		return
	}
	cloned, _ := proto.Clone(state).(*agentv1.ConversationStateStructure)
	if cloned == nil {
		return
	}
	_, hasMissing := sanitizeCursorAccountStateWithStatus(cloned)
	// Cursor emits an initial header-only checkpoint ([system, <user_info>],
	// turns=0) at the start of a turn before any user/assistant exchange is
	// committed. Never persist that empty bootstrap stub or let it overwrite a
	// completed checkpoint if the stream is canceled or interrupted early.
	if !cursorAccountStateHasConversation(cloned) {
		return
	}
	cursorAgentMemory.mu.Lock()
	cursorAgentMemory.states[conversationID] = cloned
	cursorAgentMemory.stateHasMissing[conversationID] = hasMissing
	cursorAgentMemory.stateGen[conversationID]++
	gen := cursorAgentMemory.stateGen[conversationID]
	cursorAgentMemory.mu.Unlock()
	raw, err := proto.Marshal(cloned)
	if err != nil {
		return
	}
	path := cursorAccountStatePath(conversationID)
	if path == "" {
		return
	}
	cursorAgentMemory.enqueueDiskJob(cursorAccountDiskJob{
		kind:   cursorAccountDiskJobState,
		convID: conversationID,
		gen:    gen,
		path:   path,
		data:   raw,
	})
}

// cursorAccountStateHasConversation reports whether state actually records at
// least one turn, summary, or non-scaffolding conversation message rather than
// only the pre-turn [system, <user_info>] bootstrap header.
func cursorAccountStateHasConversation(state *agentv1.ConversationStateStructure) bool {
	if state == nil {
		return false
	}
	if len(state.GetTurns()) > 0 ||
		len(state.GetSummary()) > 0 ||
		len(state.GetSummaryArchive()) > 0 ||
		len(state.GetSummaryArchives()) > 0 ||
		len(state.GetRecentUserMessageIds()) > 0 ||
		state.GetRecentUserMessageIdsOlderTurnCount() > 0 {
		return true
	}
	for _, id := range state.GetRootPromptMessagesJson() {
		if len(id) == 0 {
			continue
		}
		meta, found := inspectCursorRootMessageBlobByID(id)
		if !found {
			// Unknown/unbacked root ID (such as a unit-test fixture): treat as non-empty.
			return true
		}
		if !meta.parsed {
			return true
		}
		if meta.empty {
			continue
		}
		if meta.isSummary {
			return true
		}
		switch meta.role {
		case "system":
			continue
		case "user":
			if !meta.isUserInfo {
				return true
			}
		case "assistant", "tool":
			return true
		default:
			return true
		}
	}
	return false
}

// cursorAccountStateCoversHistory reports whether state is a non-empty
// checkpoint rather than a pre-turn [system, <user_info>] bootstrap stub.
func cursorAccountStateCoversHistory(state *agentv1.ConversationStateStructure, _ []*agentv1.ConversationHistoryMessage) bool {
	return cursorAccountStateHasConversation(state)
}

type cursorRootBlobMeta struct {
	id         []byte
	role       string
	empty      bool
	isUserInfo bool
	isSummary  bool
}

// sanitizeCursorAccountState repairs checkpoints whose root_prompt_messages_json
// was polluted by raw KV SetBlob writes (foreign system prompts, empty assistant
// placeholders, duplicate <user_info> headers, or pre-compaction messages
// re-appended ahead of a newer <summary> block).
func sanitizeCursorAccountState(state *agentv1.ConversationStateStructure) bool {
	changed, _ := sanitizeCursorAccountStateWithStatus(state)
	return changed
}

func sanitizeCursorAccountStateWithStatus(state *agentv1.ConversationStateStructure) (changed bool, hasMissingBlobs bool) {
	if state == nil || len(state.RootPromptMessagesJson) == 0 {
		return false, false
	}
	cleaned, changed, hasMissing := sanitizeCursorAccountRootMessagesWithStatus(state.RootPromptMessagesJson)
	if changed {
		state.RootPromptMessagesJson = cleaned
	}
	return changed, hasMissing
}

func sanitizeCursorAccountRootMessages(ids [][]byte) ([][]byte, bool) {
	cleaned, changed, _ := sanitizeCursorAccountRootMessagesWithStatus(ids)
	return cleaned, changed
}

func sanitizeCursorAccountRootMessagesWithStatus(ids [][]byte) ([][]byte, bool, bool) {
	if len(ids) == 0 {
		return ids, false, false
	}
	kept := make([]cursorRootBlobMeta, 0, len(ids))
	changed := false
	hasMissing := false
	seen := make(map[string]struct{}, len(ids))
	for index, id := range ids {
		if len(id) == 0 {
			changed = true
			continue
		}
		hexID := hex.EncodeToString(id)
		meta := cursorRootBlobMeta{id: append([]byte(nil), id...)}
		if inspected, found := inspectCursorRootMessageBlobByID(id); found {
			if inspected.parsed {
				meta.role = inspected.role
				meta.empty = inspected.empty
				meta.isUserInfo = inspected.isUserInfo
				meta.isSummary = inspected.isSummary
				if index > 0 && inspected.role == "system" {
					changed = true
					continue
				}
				if inspected.role == "assistant" && inspected.empty {
					changed = true
					continue
				}
				if len(kept) > 1 && inspected.role == "user" && inspected.isUserInfo {
					changed = true
					continue
				}
			}
		} else {
			hasMissing = true
		}
		if _, dup := seen[hexID]; dup && (meta.role == "system" || meta.isUserInfo || meta.isSummary) {
			changed = true
			continue
		}
		seen[hexID] = struct{}{}
		kept = append(kept, meta)
	}
	latestSummaryIdx := -1
	for index := len(kept) - 1; index > 0; index-- {
		if kept[index].isSummary {
			latestSummaryIdx = index
			break
		}
	}
	if latestSummaryIdx > 0 {
		headerEnd := 0
		if headerEnd < latestSummaryIdx && kept[headerEnd].role == "system" {
			headerEnd++
		}
		if headerEnd < latestSummaryIdx && kept[headerEnd].role == "user" && kept[headerEnd].isUserInfo {
			headerEnd++
		}
		if headerEnd < latestSummaryIdx {
			collapsed := make([]cursorRootBlobMeta, 0, headerEnd+(len(kept)-latestSummaryIdx))
			collapsed = append(collapsed, kept[:headerEnd]...)
			collapsed = append(collapsed, kept[latestSummaryIdx:]...)
			kept = collapsed
			changed = true
		}
	}
	if !changed {
		return ids, false, hasMissing
	}
	out := make([][]byte, 0, len(kept))
	for _, item := range kept {
		out = append(out, item.id)
	}
	return out, true, hasMissing
}

// inspectCursorRootMessageBlobByID returns memoized metadata for a content-addressed
// root message blob so repeated sanitization passes never re-parse the same JSON.
func inspectCursorRootMessageBlobByID(id []byte) (cursorCachedBlobMeta, bool) {
	if len(id) == 0 {
		return cursorCachedBlobMeta{}, false
	}
	key := hex.EncodeToString(id)
	if cached, ok := cursorAgentMemory.getBlobMeta(key); ok {
		return cached, true
	}
	data, ok := cursorAccountBlob(id)
	if !ok || len(data) == 0 {
		return cursorCachedBlobMeta{}, false
	}
	role, empty, isUserInfo, isSummary, parsed := inspectCursorRootMessageBlob(data)
	meta := cursorCachedBlobMeta{
		role:       role,
		empty:      empty,
		isUserInfo: isUserInfo,
		isSummary:  isSummary,
		parsed:     parsed,
	}
	cursorAgentMemory.putBlobMeta(key, meta)
	return meta, true
}

func inspectCursorRootMessageBlob(data []byte) (role string, empty bool, isUserInfo bool, isSummary bool, ok bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false, false, false, false
	}
	var envelope struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return "", false, false, false, false
	}
	role = strings.ToLower(strings.TrimSpace(envelope.Role))
	if role == "" {
		return "", false, false, false, false
	}
	rawContent := bytes.TrimSpace(envelope.Content)
	if len(rawContent) == 0 || bytes.Equal(rawContent, []byte("null")) || bytes.Equal(rawContent, []byte("[]")) || bytes.Equal(rawContent, []byte(`""`)) {
		return role, true, false, false, true
	}
	var text string
	if err := json.Unmarshal(rawContent, &text); err == nil {
		trimmedText := strings.TrimSpace(sanitizeCursorAccountTextDelta(text))
		if trimmedText == "" {
			return role, true, false, false, true
		}
		isUserInfo = isCursorBootstrapScaffoldingText(trimmedText)
		isSummary = role == "user" && strings.HasPrefix(trimmedText, "<summary>")
		return role, false, isUserInfo, isSummary, true
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(rawContent, &parts); err == nil {
		if len(parts) == 0 {
			return role, true, false, false, true
		}
		var firstPart struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(parts[0], &firstPart) == nil {
			trimmedText := strings.TrimSpace(sanitizeCursorAccountTextDelta(firstPart.Text))
			isUserInfo = isCursorBootstrapScaffoldingText(trimmedText)
			isSummary = role == "user" && strings.HasPrefix(trimmedText, "<summary>")
			if role == "assistant" && len(parts) == 1 && (firstPart.Type == "" || firstPart.Type == "text") && trimmedText == "" {
				return role, true, false, false, true
			}
		}
		return role, false, isUserInfo, isSummary, true
	}
	return role, false, false, false, true
}

func isCursorBootstrapScaffoldingText(trimmedText string) bool {
	if strings.HasPrefix(trimmedText, "<user_info>") {
		return true
	}
	if strings.HasPrefix(trimmedText, "<system_reminder>") && !strings.Contains(trimmedText, "<user_query>") {
		return true
	}
	return false
}

func cursorAccountLoadState(conversationID string) *agentv1.ConversationStateStructure {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil
	}
	cursorAgentMemory.mu.Lock()
	if state := cursorAgentMemory.states[conversationID]; state != nil {
		cloned, _ := proto.Clone(state).(*agentv1.ConversationStateStructure)
		hasMissing := cursorAgentMemory.stateHasMissing[conversationID]
		cursorAgentMemory.mu.Unlock()
		if hasMissing && cloned != nil {
			changed, stillMissing := sanitizeCursorAccountStateWithStatus(cloned)
			if changed || !stillMissing {
				cursorAgentMemory.mu.Lock()
				if cursorAgentMemory.states[conversationID] == state {
					if updated, ok := proto.Clone(cloned).(*agentv1.ConversationStateStructure); ok {
						cursorAgentMemory.states[conversationID] = updated
					}
					cursorAgentMemory.stateHasMissing[conversationID] = stillMissing
				}
				cursorAgentMemory.mu.Unlock()
			}
		}
		return cloned
	}
	cursorAgentMemory.mu.Unlock()
	path := cursorAccountStatePath(conversationID)
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	state := &agentv1.ConversationStateStructure{}
	if err := proto.Unmarshal(raw, state); err != nil {
		return nil
	}
	_, hasMissing := sanitizeCursorAccountStateWithStatus(state)
	if !cursorAccountStateHasConversation(state) {
		return nil
	}
	cloned, _ := proto.Clone(state).(*agentv1.ConversationStateStructure)
	if cloned == nil {
		return state
	}
	cursorAgentMemory.mu.Lock()
	cursorAgentMemory.states[conversationID] = cloned
	cursorAgentMemory.stateHasMissing[conversationID] = hasMissing
	cursorAgentMemory.mu.Unlock()
	out, _ := proto.Clone(cloned).(*agentv1.ConversationStateStructure)
	if out == nil {
		return cloned
	}
	return out
}

func cursorAccountRememberBlob(id, data []byte) {
	if len(id) == 0 {
		return
	}
	key := hex.EncodeToString(id)
	copied := append([]byte(nil), data...)
	cursorAgentMemory.mu.Lock()
	cursorAgentMemory.putBlobLocked(key, copied)
	_, alreadyPersisted := cursorAgentMemory.persistedBlobKey[key]
	if !alreadyPersisted {
		if len(cursorAgentMemory.persistedBlobKey) >= cursorAccountMaxBlobMetaCacheEntries {
			clear(cursorAgentMemory.persistedBlobKey)
		}
		cursorAgentMemory.persistedBlobKey[key] = struct{}{}
	}
	cursorAgentMemory.mu.Unlock()
	if alreadyPersisted {
		return
	}
	path := cursorAccountBlobShardedPath(key)
	if path == "" {
		return
	}
	cursorAgentMemory.enqueueDiskJob(cursorAccountDiskJob{
		kind: cursorAccountDiskJobBlob,
		path: path,
		data: copied,
	})
}

func cursorAccountPrintablePrefix(data []byte, limit int) string {
	if len(data) > limit {
		data = data[:limit]
	}
	out := make([]rune, 0, len(data))
	for _, b := range data {
		if b >= 32 && b < 127 {
			out = append(out, rune(b))
		} else {
			out = append(out, '.')
		}
	}
	return string(out)
}

func cursorAccountStateFromBlob(data []byte) *agentv1.ConversationStateStructure {
	state := &agentv1.ConversationStateStructure{}
	if err := proto.Unmarshal(data, state); err != nil {
		return nil
	}
	if state.GetMode() == agentv1.AgentMode_AGENT_MODE_UNSPECIFIED {
		return nil
	}
	if len(state.GetTurns()) == 0 && len(state.GetRootPromptMessagesJson()) == 0 {
		return nil
	}
	for _, root := range state.GetRootPromptMessagesJson() {
		if len(root) != 32 {
			return nil
		}
	}
	return state
}

func cursorAccountBlobSummary() string {
	cursorAgentMemory.mu.Lock()
	defer cursorAgentMemory.mu.Unlock()
	parts := make([]string, 0, len(cursorAgentMemory.blobs))
	for key, elem := range cursorAgentMemory.blobs {
		data := elem.Value.(*cursorBlobLRUEntry).data
		state := &agentv1.ConversationStateStructure{}
		kind := "raw"
		if err := proto.Unmarshal(data, state); err == nil && (len(state.GetTurns()) > 0 || len(state.GetRootPromptMessagesJson()) > 0 || state.GetMode() != agentv1.AgentMode_AGENT_MODE_UNSPECIFIED) {
			var fields []string
			state.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
				fields = append(fields, string(field.Name()))
				return true
			})
			kind = fmt.Sprintf("state turns=%d root=%d mode=%s fields=%s", len(state.GetTurns()), len(state.GetRootPromptMessagesJson()), state.GetMode(), strings.Join(fields, "+"))
			for index, root := range state.GetRootPromptMessagesJson() {
				hexPrefix := hex.EncodeToString(root)
				if len(hexPrefix) > 16 {
					hexPrefix = hexPrefix[:16]
				}
				kind += fmt.Sprintf(" r%d=%d:%s", index, len(root), hexPrefix)
			}
		}
		prefix := cursorAccountPrintablePrefix(data, 60)
		parts = append(parts, fmt.Sprintf("%s bytes=%d %s prefix=%q", key[:min(8, len(key))], len(data), kind, prefix))
	}
	return strings.Join(parts, "; ")
}

func cursorAccountBlob(id []byte) ([]byte, bool) {
	if data, ok := cursorAccountBlobExact(id); ok {
		return data, true
	}
	// GetBlob sends a longer id whose first field is the 32-byte id from SetBlob.
	if len(id) >= 34 && id[0] == 0x0a && id[1] == 0x20 {
		if data, ok := cursorAccountBlobExact(id[2:34]); ok {
			return data, true
		}
	}
	return nil, false
}

func cursorAccountBlobExact(id []byte) ([]byte, bool) {
	if len(id) == 0 {
		return nil, false
	}
	key := hex.EncodeToString(id)
	cursorAgentMemory.mu.Lock()
	if data, ok := cursorAgentMemory.getBlobLocked(key); ok {
		copied := append([]byte(nil), data...)
		cursorAgentMemory.mu.Unlock()
		return copied, true
	}
	cursorAgentMemory.mu.Unlock()
	// Prefer new sharded subdirectory layout, transparently falling back to legacy flat layout.
	var data []byte
	var err error
	if sharded := cursorAccountBlobShardedPath(key); sharded != "" {
		data, err = os.ReadFile(sharded)
	}
	if err != nil || len(data) == 0 {
		legacy := cursorAccountBlobPath(key)
		if legacy == "" {
			return nil, false
		}
		data, err = os.ReadFile(legacy)
		if err != nil {
			return nil, false
		}
	}
	copied := append([]byte(nil), data...)
	cursorAgentMemory.mu.Lock()
	cursorAgentMemory.putBlobLocked(key, copied)
	cursorAgentMemory.mu.Unlock()
	return data, true
}

func cursorAccountStatePath(conversationID string) string {
	root := strings.TrimSpace(appdata.HistoryRootPath())
	if root == "" || strings.TrimSpace(conversationID) == "" {
		return ""
	}
	return filepath.Join(root, conversationID, "cursor-agent-state.bin")
}

func cursorAccountTurnStatesDir(conversationID string) string {
	root := strings.TrimSpace(appdata.HistoryRootPath())
	if root == "" || strings.TrimSpace(conversationID) == "" {
		return ""
	}
	return filepath.Join(root, conversationID, "cursor-agent-turn-states")
}

func cursorAccountTurnStatePath(conversationID string, turnSeq int64) string {
	dir := cursorAccountTurnStatesDir(conversationID)
	if dir == "" || turnSeq <= 0 {
		return ""
	}
	return filepath.Join(dir, fmt.Sprintf("before-turn-%d.bin", turnSeq))
}

func parseCursorAccountTurnStateFilename(name string) (int64, bool) {
	if !strings.HasPrefix(name, "before-turn-") || !strings.HasSuffix(name, ".bin") {
		return 0, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, "before-turn-"), ".bin")
	if raw == "" {
		return 0, false
	}
	turn, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || turn <= 0 {
		return 0, false
	}
	return turn, true
}

func cursorAccountBlobRootDir() string {
	root := strings.TrimSpace(appdata.HistoryRootPath())
	if root == "" {
		return ""
	}
	return filepath.Join(root, "cursor-agent-blobs")
}

func cursorAccountBlobPath(key string) string {
	dir := cursorAccountBlobRootDir()
	if dir == "" || key == "" {
		return ""
	}
	return filepath.Join(dir, key)
}

func cursorAccountBlobShardedPath(key string) string {
	dir := cursorAccountBlobRootDir()
	if dir == "" || key == "" {
		return ""
	}
	if len(key) < 2 {
		return filepath.Join(dir, key)
	}
	return filepath.Join(dir, key[:2], key)
}

// CursorBlobCacheStats summarizes on-disk and in-memory Cursor KV blob usage.
type CursorBlobCacheStats struct {
	FileCount     int   `json:"fileCount"`
	TotalBytes    int64 `json:"totalBytes"`
	MemoryEntries int   `json:"memoryEntries"`
	MemoryBytes   int64 `json:"memoryBytes"`
}

// CursorBlobPruneResult reports the result of safely pruning unreferenced blobs.
type CursorBlobPruneResult struct {
	DeletedFiles   int   `json:"deletedFiles"`
	FreedBytes     int64 `json:"freedBytes"`
	RemainingFiles int   `json:"remainingFiles"`
	RemainingBytes int64 `json:"remainingBytes"`
	ProtectedFiles int   `json:"protectedFiles"`
}

// GetCursorBlobCacheStats returns current Cursor KV blob storage and memory stats.
func GetCursorBlobCacheStats() (CursorBlobCacheStats, error) {
	stats := CursorBlobCacheStats{}
	cursorAgentMemory.mu.Lock()
	stats.MemoryEntries = len(cursorAgentMemory.blobs)
	stats.MemoryBytes = cursorAgentMemory.blobBytes
	cursorAgentMemory.mu.Unlock()

	blobRoot := cursorAccountBlobRootDir()
	if blobRoot == "" {
		return stats, nil
	}
	err := walkCursorBlobFiles(blobRoot, func(_ string, _ string, info os.FileInfo) {
		stats.FileCount++
		stats.TotalBytes += info.Size()
	})
	if err != nil && !os.IsNotExist(err) {
		return stats, err
	}
	return stats, nil
}

// PruneCursorBlobCache removes unreferenced Cursor KV blob files older than
// olderThanDays (0 removes all unreferenced blobs). Every blob referenced by
// any saved cursor-agent-state.bin, turn snapshot, or live memory cache is
// strictly protected so no conversation loses context.
func PruneCursorBlobCache(olderThanDays int) (CursorBlobPruneResult, error) {
	FlushCursorAccountDiskWrites()
	result := CursorBlobPruneResult{}
	blobRoot := cursorAccountBlobRootDir()
	if blobRoot == "" {
		return result, nil
	}
	referenced := collectProtectedCursorBlobKeys()
	result.ProtectedFiles = len(referenced)
	var cutoff time.Time
	if olderThanDays > 0 {
		cutoff = time.Now().Add(-time.Duration(olderThanDays) * 24 * time.Hour)
	}
	err := walkCursorBlobFiles(blobRoot, func(fullPath string, key string, info os.FileInfo) {
		if _, protected := referenced[key]; protected {
			result.RemainingFiles++
			result.RemainingBytes += info.Size()
			return
		}
		if !cutoff.IsZero() && info.ModTime().After(cutoff) {
			result.RemainingFiles++
			result.RemainingBytes += info.Size()
			return
		}
		if rmErr := os.Remove(fullPath); rmErr == nil {
			result.DeletedFiles++
			result.FreedBytes += info.Size()
		} else {
			result.RemainingFiles++
			result.RemainingBytes += info.Size()
		}
	})
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	return result, nil
}

func walkCursorBlobFiles(blobRoot string, visit func(fullPath string, key string, info os.FileInfo)) error {
	entries, err := os.ReadDir(blobRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(blobRoot, name)
		if entry.IsDir() {
			subEntries, subErr := os.ReadDir(full)
			if subErr != nil {
				continue
			}
			for _, sub := range subEntries {
				if sub.IsDir() {
					continue
				}
				info, infoErr := sub.Info()
				if infoErr != nil {
					continue
				}
				visit(filepath.Join(full, sub.Name()), sub.Name(), info)
			}
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		visit(full, name, info)
	}
	return nil
}

func collectProtectedCursorBlobKeys() map[string]struct{} {
	protected := make(map[string]struct{})
	addID := func(raw []byte) {
		if len(raw) == 0 {
			return
		}
		protected[hex.EncodeToString(raw)] = struct{}{}
		if len(raw) >= 34 && raw[0] == 0x0a && raw[1] == 0x20 {
			protected[hex.EncodeToString(raw[2:34])] = struct{}{}
		}
	}
	addState := func(state *agentv1.ConversationStateStructure) {
		if state == nil {
			return
		}
		for _, id := range state.GetRootPromptMessagesJson() {
			addID(id)
		}
		for _, id := range state.GetTurns() {
			addID(id)
			// Also protect nested user_message and step blobs referenced inside each turn blob.
			if rawTurn, ok := cursorAccountBlob(id); ok && len(rawTurn) > 0 {
				turn := &agentv1.ConversationTurnStructure{}
				if proto.Unmarshal(rawTurn, turn) == nil {
					if agentTurn := turn.GetAgentConversationTurn(); agentTurn != nil {
						addID(agentTurn.GetUserMessage())
						for _, stepID := range agentTurn.GetSteps() {
							addID(stepID)
						}
					}
				}
			}
		}
		addID(state.GetSummary())
		addID(state.GetSummaryArchive())
		for _, id := range state.GetSummaryArchives() {
			addID(id)
		}
		addID(state.GetPlan())
		for _, id := range state.GetTodos() {
			addID(id)
		}
		for _, id := range state.GetRecentUserMessageIds() {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				protected[trimmed] = struct{}{}
			}
		}
	}

	// 1. Live in-memory states and cached blobs.
	cursorAgentMemory.mu.Lock()
	liveStates := make([]*agentv1.ConversationStateStructure, 0, len(cursorAgentMemory.states))
	for _, st := range cursorAgentMemory.states {
		if st != nil {
			liveStates = append(liveStates, st)
		}
	}
	for key := range cursorAgentMemory.blobs {
		protected[key] = struct{}{}
	}
	cursorAgentMemory.mu.Unlock()
	for _, st := range liveStates {
		addState(st)
	}

	// 2. All persisted conversation checkpoints and turn snapshots on disk.
	historyRoot := strings.TrimSpace(appdata.HistoryRootPath())
	if historyRoot == "" {
		return protected
	}
	convDirs, err := os.ReadDir(historyRoot)
	if err != nil {
		return protected
	}
	loadStateFile := func(path string) {
		raw, readErr := os.ReadFile(path)
		if readErr != nil || len(raw) == 0 {
			return
		}
		st := &agentv1.ConversationStateStructure{}
		if proto.Unmarshal(raw, st) == nil {
			addState(st)
		}
	}
	for _, entry := range convDirs {
		if !entry.IsDir() || entry.Name() == "cursor-agent-blobs" || entry.Name() == "_debug" {
			continue
		}
		convDir := filepath.Join(historyRoot, entry.Name())
		loadStateFile(filepath.Join(convDir, "cursor-agent-state.bin"))
		turnDir := filepath.Join(convDir, "cursor-agent-turn-states")
		if turnEntries, turnErr := os.ReadDir(turnDir); turnErr == nil {
			for _, te := range turnEntries {
				if !te.IsDir() && strings.HasSuffix(te.Name(), ".bin") {
					loadStateFile(filepath.Join(turnDir, te.Name()))
				}
			}
		}
	}
	return protected
}

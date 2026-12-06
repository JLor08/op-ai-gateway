// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// loopbackBaseFromAddr turns an OP_AI_GATEWAY_ADDR value (host:port) into the
// base URL the process uses to call ITSELF over loopback. TLS is terminated
// externally (nginx), so this is always plain HTTP on 127.0.0.1. Mirrors the
// port handling of cmd/gateway/main.go:portFromAddr and the runHealthcheck
// loopback precedent.
func loopbackBaseFromAddr(addr string) string {
	port := "8080"
	if i := strings.LastIndex(addr, ":"); i >= 0 && i+1 < len(addr) {
		port = addr[i+1:]
	}
	return "http://127.0.0.1:" + port
}

type sseKind int

const (
	sseIgnore sseKind = iota
	sseDelta
	sseDone
	sseError
	sseUsage
)

type sseDeltaEvent struct {
	Content   string
	Reasoning string
	ErrCode   string
	ErrMsg    string
	// OutputTokens carries the completion-token count from the terminal usage
	// chunk (kind sseUsage). Requested via stream_options.include_usage on the
	// loopback body; the exact figure the real tokens/sec is computed from.
	OutputTokens int
}

// parseChatSSELine mirrors portal-ui/src/components/shared/chatStream.ts:parseLine.
func parseChatSSELine(line string) (sseDeltaEvent, sseKind) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "data:") {
		return sseDeltaEvent{}, sseIgnore
	}
	data := strings.TrimSpace(trimmed[len("data:"):])
	if data == "[DONE]" {
		return sseDeltaEvent{}, sseDone
	}
	var chunk struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return sseDeltaEvent{}, sseIgnore
	}
	if chunk.Error != nil {
		return sseDeltaEvent{ErrCode: chunk.Error.Code, ErrMsg: chunk.Error.Message}, sseError
	}
	var ev sseDeltaEvent
	if len(chunk.Choices) > 0 {
		d := chunk.Choices[0].Delta
		ev.Content = d.Content
		ev.Reasoning = d.ReasoningContent
		if ev.Reasoning == "" {
			ev.Reasoning = d.Reasoning
		}
	}
	if ev.Content == "" && ev.Reasoning == "" {
		// The terminal usage chunk (stream_options.include_usage) carries no
		// delta content but the exact completion-token count -- surface it as
		// sseUsage rather than dropping it as an empty delta (issue #56).
		if chunk.Usage != nil && chunk.Usage.CompletionTokens > 0 {
			return sseDeltaEvent{OutputTokens: chunk.Usage.CompletionTokens}, sseUsage
		}
		return sseDeltaEvent{}, sseIgnore
	}
	return ev, sseDelta
}

// flooredRate returns count/window in per-second units, but only when the window
// is at least minGatewayRateWindow -- the same floor passthrough_usage_scan.go,
// benchmark_runner.go and liveProgressDTO apply. Below it (the first content
// delta of every turn lands microseconds after firstContentAt) the divisor is
// tiny and the rate is nonsense, so it returns 0 (issue #56). A non-positive
// count also returns 0.
func flooredRate(count int, window time.Duration) float64 {
	if count > 0 && window >= minGatewayRateWindow {
		return float64(count) / window.Seconds()
	}
	return 0
}

var (
	ErrRunAlreadyActive = errors.New("gateway.chat_run_active")
	ErrTooManyRuns      = errors.New("gateway.chat_run_limit")
)

type runEvent struct {
	Event     string      `json:"-"` // "snapshot" | "delta" | "audio" | "done"
	Reasoning string      `json:"reasoning,omitempty"`
	Content   string      `json:"content,omitempty"`
	Metrics   *runMetrics `json:"metrics,omitempty"`
	Status    string      `json:"status,omitempty"`
	Err       string      `json:"error,omitempty"`
	// Kind and ElapsedMs are per-RUN facts, not per-event ones, so they ride on
	// `snapshot` and `done` only -- exactly where Metrics already rides, and for
	// the same reason: a delta describes the increment, a snapshot describes the
	// run. The client anchors its own clock on the age a snapshot gave it and
	// ticks locally between snapshots, so repeating either on every delta would
	// add a per-token cost to every text run and buy nothing.
	Kind      string `json:"kind,omitempty"`
	ElapsedMs int64  `json:"elapsed_ms,omitempty"`
	// ContentParts is the turn's STRUCTURED content, exactly as
	// CommitAssistant stored it (portal.AssistantTurn.ContentParts) -- the
	// one and only output of an image or speech run. Content above is the
	// streamed TEXT buffer, and such a run never writes a byte into it, so
	// without this field the terminal event of a successful image or speech run
	// carries no content at all: the client sets the bubble to "" and its own
	// empty-tail prune then deletes the turn it just generated, leaving the
	// post-`done` canonical refetch as the ONLY thing between the user and a
	// blank thread. The event now carries what was stored, so the refetch is an
	// optimisation again rather than a load-bearing repair.
	//
	// It rides on `snapshot` and `done` only, like Kind/ElapsedMs and for the
	// same reason -- and a late subscriber inside the eviction grace, which is
	// served the terminal state as a `snapshot` and never sees a `done`, needs
	// it just as much.
	//
	// One kind fills BOTH: a streamed transcription's deltas are the text buffer
	// as they arrive, and its commit then carries the transcript as parts (the
	// shape its one-shot answer is committed in). The two say the same text, and
	// the client takes the parts when there are any (contentOf), so the done
	// frame's restatement of the transcript replaces what the deltas built.
	//
	// STRICTLY WHAT WAS COMMITTED: finishRunWithParts clears it when
	// CommitAssistant fails, so a turn the store refused (portal.chat_too_large
	// above all) is not rendered as though it had been saved. json.RawMessage,
	// not a decoded shape: this is the blob the turn was committed with and this
	// layer has no business re-encoding it. The image bytes it carries inline
	// are the ones CommitAssistant moved into chat_blobs: the stored transcript
	// holds the same image by reference (a /api/portal/chat-blobs/ url), which
	// the post-`done` canonical refetch delivers.
	ContentParts json.RawMessage `json:"content_parts,omitempty"`
	// Audio is one chunk of the audio a STREAMING speech run is generating, carried by
	// the `audio` event only (never snapshot, delta or done): the PCM the composer plays
	// as it arrives. It is not part of any buffer, so a snapshot cannot replay it and a
	// late subscriber is served the terminal turn's WAV (ContentParts) instead. See
	// runAudio.
	Audio *runAudio `json:"audio,omitempty"`
}

type runMetrics struct {
	TTFTMs      int64 `json:"ttft_ms,omitempty"`
	ReasoningMs int64 `json:"reasoning_ms,omitempty"`
	// CharsPerSecond is the turn's output rate in CHARACTERS per second (the
	// portal labels it "chars/s" / "Zeichen/s"). Runes, not bytes -- and
	// deliberately not named TPS: `tps` collides with the real tokens/sec on the
	// activity surfaces, and this is a character rate (issue #56). The `tps` wire
	// key is kept so existing chat history still renders.
	CharsPerSecond float64 `json:"tps,omitempty"`
	// TokensPerSecond is the real output tokens/sec, from the upstream's own
	// terminal usage chunk over the generation window. It exists only once the
	// turn has completed (the exact count arrives with the usage chunk), so it is
	// absent -- not zero -- mid-turn, and on turns whose upstream reported no
	// usage (issue #56).
	TokensPerSecond float64 `json:"tokens_per_second,omitempty"`
}

type ChatRun struct {
	ID     string
	ChatID string
	UserID string

	// startedAt is the run's own start instant, set once at construction and
	// never written again -- so it is safe to read under r.mu in
	// snapshotLocked without a self-locking accessor. It exists because a
	// client cannot compute an honest age: a reopened or second tab never saw
	// the moment of Send, and every view must show the same true number.
	startedAt time.Time

	mu sync.Mutex
	// kind mirrors the thread's pinned kind ("" for text, "image"), set by
	// launchRun from the prepared settings. It is the SAME value that selects
	// the request the executor makes, so the UI can never describe a turn the
	// executor did not run.
	//
	// Guarded by mu and NOT grouped with the immutable identity fields above:
	// the run is registered (and therefore reachable by GET runs/active and by
	// a subscriber) from reserveRun onwards, which is strictly before
	// launchRun writes this -- so the write genuinely races those readers
	// unless it is synchronized. startedAt needs no such guard because it is
	// written by the constructor, before any reference escapes.
	kind      string
	status    string // running | completed | error | canceled
	reasoning strings.Builder
	content   strings.Builder
	// contentParts is the structured content the terminal commit ACTUALLY
	// stored, set once by finish and nil for every run whose output was the
	// streamed text buffer (and for every run whose commit failed). It is the
	// run's own copy of what the transcript now holds, so a subscriber can be
	// told the truth about an image turn without refetching the document --
	// see runEvent.ContentParts.
	contentParts json.RawMessage
	metrics      runMetrics
	errMsg       string
	cancel       func()
	subscribers  map[chan runEvent]struct{}
	endedAt      time.Time

	// commitState is the ONE atomic word a voice run's commit and every cancel of it
	// arbitrate on (see voiceRunRunning). Zero is voiceRunRunning, so a run is born
	// undecided. It is an atomic, not an r.mu field, so the run goroutine (which claims
	// the commit) and the orchestrator goroutine (which claims the cancel) decide the
	// race without sharing a lock; every other kind of run never reads it.
	commitState atomic.Int32
}

// The states of a voice run's commit-vs-cancel arbitration (ChatRun.commitState). The
// word only ever leaves voiceRunRunning, exactly once, by a compare-and-swap -- so the
// run's commit and a cancel can never BOTH win:
//
//   - voiceRunRunning: undecided. The run has not yet claimed its commit and nothing has
//     claimed its cancel; either may still win.
//   - voiceRunCommitting: the run claimed its commit (claimCommit) -- its true point of
//     no return. The commit write runs under context.WithoutCancel, so from here a cancel
//     can no longer un-do it, and a resume must NOT cancel-and-extend (it would
//     double-commit the utterance). The run's status stays "running" for the whole write,
//     so status alone cannot tell the orchestrator this.
//   - voiceRunCanceled: a cancel claimed the run first (claimCancel, via cancelContext).
//     The run's own claimCommit now fails, so it commits NOTHING.
const (
	voiceRunRunning    int32 = 0
	voiceRunCommitting int32 = 1
	voiceRunCanceled   int32 = 2
)

// claimCommit is the voice run's point of no return: it atomically moves
// running->committing and reports whether the run won. true means no cancel got there
// first, so the caller may now commit under context.WithoutCancel; false means a cancel
// already claimed the run, so the caller must commit NOTHING. Only the run goroutine
// calls it, once.
func (r *ChatRun) claimCommit() bool {
	return r.commitState.CompareAndSwap(voiceRunRunning, voiceRunCommitting)
}

// claimCancel atomically moves running->canceled and reports whether the cancel won.
// true means the run had not committed and now never will (its claimCommit fails);
// false means the run is already committing (or was already canceled), so the cancel
// cannot un-do the commit. cancelContext calls it before cancelling the context, so every
// cancel path claims; the orchestrator's resume calls it directly because the claim, not
// the cancel, is the decision to cancel-and-extend.
func (r *ChatRun) claimCancel() bool {
	return r.commitState.CompareAndSwap(voiceRunRunning, voiceRunCanceled)
}

// isCommitting reports whether the run claimed its commit (the point of no return).
// Race-free (atomic load); safe to call from a goroutine that does not hold r.mu.
func (r *ChatRun) isCommitting() bool { return r.commitState.Load() == voiceRunCommitting }

// commitUndecided reports whether neither the commit nor a cancel has claimed the run
// yet, i.e. a cancel could still win. A READ for the resume pre-check only; the decision
// itself is claimCancel's CAS, never this load.
func (r *ChatRun) commitUndecided() bool { return r.commitState.Load() == voiceRunRunning }

// newChatRun stamps startedAt from time.Now() directly rather than from the
// service Clock most of this package's timestamps come from. A ChatRun has no
// clock dependency today, and this instant is only ever used to MEASURE an
// elapsed duration against a later time.Now() -- never persisted, compared with
// a stored timestamp, or rendered as a date -- so a wall-clock reading is the
// honest source and threading a Clock through for it would buy nothing.
func newChatRun(id, chatID, userID string, cancel func()) *ChatRun {
	return &ChatRun{
		ID: id, ChatID: chatID, UserID: userID,
		startedAt: time.Now(),
		status:    "running", cancel: cancel,
		subscribers: map[chan runEvent]struct{}{},
	}
}

// setKind records the thread's pinned kind on the run. Called by launchRun
// before the executor goroutine starts and before the 201 is written.
func (r *ChatRun) setKind(kind string) {
	r.mu.Lock()
	r.kind = kind
	r.mu.Unlock()
}

// kindValue reads the run's kind. Self-locking: never call it from a function
// that already holds r.mu (use r.kind directly there).
func (r *ChatRun) kindValue() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.kind
}

// elapsedMsLocked is the run's server-measured age in milliseconds. Once the
// run is terminal the age FREEZES at its duration: a finished run lingers in
// the registry for runEvictionDelay, and a late subscriber must be told how
// long the run took, not how long ago it started. The caller must hold r.mu
// (startedAt is immutable, endedAt is not).
func (r *ChatRun) elapsedMsLocked() int64 {
	if !r.endedAt.IsZero() {
		return r.endedAt.Sub(r.startedAt).Milliseconds()
	}
	return time.Since(r.startedAt).Milliseconds()
}

// elapsedMs is the run's server-measured age for a caller that holds no lock.
// Self-locking: never call it from a function that already holds r.mu (use
// elapsedMsLocked there).
func (r *ChatRun) elapsedMs() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.elapsedMsLocked()
}

// listView returns the three run facts the active-runs DTO needs in ONE
// acquisition of r.mu, so the row cannot report a still-running status beside
// an age that froze between two separate reads. It takes only the run's own
// lock and is called from handleActiveChatRuns AFTER ActiveForUser has released
// the registry lock -- reg.mu and r.mu are never held at the same time.
func (r *ChatRun) listView() (status, kind string, elapsedMs int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status, r.kind, r.elapsedMsLocked()
}

// cancelContext invokes the run's context cancel func under r.mu (the field is
// mu-guarded) and never while holding it. Cancel funcs are idempotent, so
// calling this on an already-cancelled or already-finished run is a no-op.
//
// It first claims the cancel on the voice commit/cancel word (claimCancel), BEFORE
// cancelling the context, so a voice run that observes its context cancelled is
// guaranteed to find the word already decided: its claimCommit then fails and it commits
// nothing. The claim's result is deliberately ignored here -- a run that has already
// claimed its commit stays committing (its write is under context.WithoutCancel, exactly
// as before); callers that must know who won (the voice resume) call claimCancel
// themselves. For every non-voice run the word is never read, so this is inert.
func (r *ChatRun) cancelContext() {
	r.claimCancel()
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *ChatRun) snapshotLocked() runEvent {
	m := r.metrics
	return runEvent{
		Event: "snapshot", Reasoning: r.reasoning.String(), Content: r.content.String(),
		Metrics: &m, Status: r.status, Err: r.errMsg,
		Kind: r.kind, ElapsedMs: r.elapsedMsLocked(),
		ContentParts: r.contentParts,
	}
}

// subscribe atomically returns the current snapshot and a channel of subsequent
// events, so no delta is lost between snapshot and registration.
func (r *ChatRun) subscribe() (runEvent, chan runEvent, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := r.snapshotLocked()
	ch := make(chan runEvent, 64)
	if r.status == "running" {
		r.subscribers[ch] = struct{}{}
	} else {
		close(ch) // already terminal: snapshot carries everything
	}
	unsub := func() {
		r.mu.Lock()
		delete(r.subscribers, ch)
		r.mu.Unlock()
	}
	return snap, ch, unsub
}

func (r *ChatRun) publish(d sseDeltaEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != "running" {
		return
	}
	r.reasoning.WriteString(d.Reasoning)
	r.content.WriteString(d.Content)
	ev := runEvent{Event: "delta", Reasoning: d.Reasoning, Content: d.Content}
	r.fanoutLocked(ev)
}

func (r *ChatRun) setMetrics(m runMetrics) {
	r.mu.Lock()
	r.metrics = m
	r.mu.Unlock()
}

// finish marks the run terminal and fans out the `done` event. parts is the
// structured content the terminal commit STORED (nil for a text run, and nil
// for any run whose commit failed): it is recorded on the run under the SAME
// acquisition of r.mu that flips the status, so no subscriber can ever be
// served a snapshot whose status and content disagree.
func (r *ChatRun) finish(status, errMsg string, parts json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != "running" {
		return
	}
	r.status = status
	r.errMsg = errMsg
	r.contentParts = parts
	r.endedAt = time.Now()
	term := r.snapshotLocked()
	term.Event = "done"
	r.fanoutLocked(term)
	for ch := range r.subscribers {
		close(ch)
		delete(r.subscribers, ch)
	}
}

// fanoutLocked non-blockingly sends to each subscriber; a full buffer drops the
// event for that slow subscriber, which recovers on its next reconnect snapshot.
func (r *ChatRun) fanoutLocked(ev runEvent) {
	for ch := range r.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (r *ChatRun) buffered() (reasoning, content string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reasoning.String(), r.content.String()
}

type chatRunRegistry struct {
	mu         sync.Mutex
	byUser     map[string]map[string]*ChatRun
	byID       map[string]*ChatRun
	maxPerUser int
}

func NewChatRunRegistry(maxPerUser int) *chatRunRegistry {
	if maxPerUser <= 0 {
		maxPerUser = 5
	}
	return &chatRunRegistry{byUser: map[string]map[string]*ChatRun{}, byID: map[string]*ChatRun{}, maxPerUser: maxPerUser}
}

// start registers a running placeholder (used by tests); production uses
// startRun in the executor which supplies a cancel func.
func (reg *chatRunRegistry) start(userID, chatID string) (*ChatRun, error) {
	return reg.add(userID, chatID, func() { /* no-op: test-only placeholder, no real cancel to run */ })
}

func (reg *chatRunRegistry) add(userID, chatID string, cancel func()) (*ChatRun, error) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	chats := reg.byUser[userID]
	if chats == nil {
		chats = map[string]*ChatRun{}
		reg.byUser[userID] = chats
	}
	if _, ok := chats[chatID]; ok {
		return nil, ErrRunAlreadyActive
	}
	if len(chats) >= reg.maxPerUser {
		return nil, ErrTooManyRuns
	}
	run := newChatRun("run_"+compactHex(16), chatID, userID, cancel)
	chats[chatID] = run
	reg.byID[run.ID] = run
	return run, nil
}

func (reg *chatRunRegistry) Get(userID, chatID string) *ChatRun {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.byUser[userID][chatID]
}

func (reg *chatRunRegistry) GetByID(userID, runID string) *ChatRun {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	run := reg.byID[runID]
	if run == nil || run.UserID != userID {
		return nil
	}
	return run
}

// ActiveForUser returns the user's runs that are CURRENTLY running. A terminal
// run lingering in the registry for its eviction grace period (runEvictionDelay)
// is NOT active and must be excluded — otherwise a reopened browser would
// resubscribe to a finished run and fabricate a chat buffer from an empty base
// (see ChatStore bootstrap). The candidates are snapshotted under the registry
// lock, which is then released BEFORE reading each run's status via its own
// mutex, so reg.mu and a run's mu are never held at the same time (no lock-order
// inversion / deadlock).
func (reg *chatRunRegistry) ActiveForUser(userID string) []*ChatRun {
	reg.mu.Lock()
	candidates := make([]*ChatRun, 0, len(reg.byUser[userID]))
	for _, r := range reg.byUser[userID] {
		candidates = append(candidates, r)
	}
	reg.mu.Unlock()

	out := make([]*ChatRun, 0, len(candidates))
	for _, r := range candidates {
		if r.statusValue() == "running" {
			out = append(out, r)
		}
	}
	return out
}

// retire unlinks a run from byUser — freeing its per-chat slot AND the per-user
// cap count — the instant it goes terminal, while KEEPING it in byID so
// GetByID still serves a late subscriber the terminal snapshot until the
// eviction-delay remove() drops it entirely. Without this, a finished run would
// linger in byUser for runEvictionDelay (30s), wrongly rejecting the chat's next
// turn as already-active (409) and counting against the per-user cap (429).
// Called from Server.finishRun on every terminal path.
//
// Only reads the run's IMMUTABLE identity fields (UserID/ChatID) under reg.mu —
// never a run.mu-guarded field — so reg.mu and a run's mu are never held at once
// (no lock-order inversion). Idempotent, and guarded like remove so a NEWER run
// that reused the same chat slot is not unlinked: unlink byUser only if it still
// points to THIS run.
func (reg *chatRunRegistry) retire(run *ChatRun) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if chats := reg.byUser[run.UserID]; chats != nil {
		if chats[run.ChatID] == run {
			delete(chats, run.ChatID)
		}
		if len(chats) == 0 {
			delete(reg.byUser, run.UserID)
		}
	}
}

// remove drops a run from the active maps (called after eviction delay). It is
// idempotent w.r.t. a run already retired from byUser (the guards below only act
// when the maps still point to THIS run), so a newer run that reused the same
// chat slot or run id is never disturbed.
func (reg *chatRunRegistry) remove(run *ChatRun) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if chats := reg.byUser[run.UserID]; chats != nil {
		if chats[run.ChatID] == run {
			delete(chats, run.ChatID)
		}
		if len(chats) == 0 {
			delete(reg.byUser, run.UserID)
		}
	}
	if reg.byID[run.ID] == run {
		delete(reg.byID, run.ID)
	}
}

// cancelChat cancels the active run (if any) for a chat and returns whether one
// was canceled.
func (reg *chatRunRegistry) cancelChat(userID, chatID string) bool {
	run := reg.Get(userID, chatID)
	if run == nil {
		return false
	}
	run.cancelContext()
	return true
}

// compactHex mirrors compactRandomHex used elsewhere; kept package-local for the
// gateway. (crypto/rand.)
func compactHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// runCheckpointInterval is the cadence of the periodic pending-checkpoint write
// during a run. It is a package-level var (not const) so tests can shrink it to
// force multiple checkpoint ticks within a run.
var runCheckpointInterval = 3 * time.Second

// chatRunKindImage, chatRunKindSpeech and chatRunKindTranscription are the three
// kinds a run can have besides text ("") -- the values portal.ChatRunSettings.Kind
// pins to the thread. Named here because the gateway branches on them in more than
// one place.
const (
	chatRunKindImage         = "image"
	chatRunKindSpeech        = "speech"
	chatRunKindTranscription = "transcription"
	// chatRunKindVoice is the Voice Chat run: a speculative text completion whose
	// answer is streamed and then synthesized to speech, with ALL chat-document
	// persistence deferred to a single finalize so a cancelled run leaves nothing to
	// undo. See chat_runs_voice.go. It is NOT a thread pin a client can submit: it is
	// set by startVoiceRun for the orchestrator's per-turn run, never by
	// PrepareChatRun, and no chat thread persists it.
	chatRunKindVoice = "voice"
)

// imageRunDeadline bounds an IMAGE run end to end. It exists because such a run
// emits NOTHING between dispatch and its finished image: with no incremental
// events, "this finishes or fails within N minutes" is the only honest thing
// the UI can promise about the wait, and a promise has to be true. A package
// var, not a const, so tests can shrink it -- mirroring runCheckpointInterval.
var imageRunDeadline = 10 * time.Minute

// speechRunDeadline bounds a SPEECH run end to end, for exactly the reason
// imageRunDeadline bounds an image run: it too is one buffered request that emits
// nothing between dispatch and its finished audio, so "this finishes or fails
// within N minutes" is the only honest thing the UI can promise about the wait.
// Same value, its own var, so the two kinds' promises can move independently and
// a test can shrink one without touching the other.
//
// It is the end-to-end bound of the BUFFERED run only. A run that streams (ADR-068,
// executeAudioRun) is bounded by it only until its first chunk of audio, like a
// transcription run, and from there the gateway relay's idle timeout watches it.
var speechRunDeadline = 10 * time.Minute

// transcriptionRunDeadline bounds a TRANSCRIPTION run, for the reason imageRunDeadline
// and speechRunDeadline bound theirs: until it has something to show, a run emits
// NOTHING between dispatch and its finished transcript, so "this finishes or fails
// within N minutes" is the only honest thing the UI can promise about the wait. Same
// value, its own var, so the kinds' promises can move independently and a test can
// shrink one without touching the others.
//
// Unlike the other two it is the budget of the WAIT, not of the whole run: the
// gateway answers a streaming model with an event stream, and the moment the first
// transcript delta arrives the stream shows for itself that it is alive -- the text
// run's argument for being unbounded -- so the run lifts the bound there, and from then
// on it is the gateway relay's idle timeout that ends a stream gone silent. A
// one-shot answer never has a first delta, so it keeps the bound to its end. See
// executeTranscriptionRun, which arms and lifts it.
var transcriptionRunDeadline = 10 * time.Minute

// runDeadlineFor returns the end-to-end bound for a run of this kind, and false
// when the kind is UNBOUNDED.
//
// Only image, speech and transcription runs are bounded: each is a single request
// whose output arrives at the end -- or, for a transcription or a streaming speech run,
// whose first delta (chunk of audio) does.
// A text run streams deltas, so the user can see for themselves that it is alive and
// the honesty argument above simply does not apply to it -- while a ceiling would
// newly kill long generations from a slow local model that complete today.
// Extending the bound to text would therefore be a behaviour change to an existing,
// overwhelmingly common path, and it needs its own decision rather than arriving as
// a side effect of the image, speech or transcription features. Do not "simplify"
// this back into one global deadline.
func runDeadlineFor(kind string) (time.Duration, bool) {
	switch kind {
	case chatRunKindImage:
		return imageRunDeadline, true
	case chatRunKindSpeech:
		return speechRunDeadline, true
	case chatRunKindTranscription:
		return transcriptionRunDeadline, true
	}
	return 0, false
}

// armsItsOwnDeadline reports whether the executor of this kind arms (and may lift) its
// own deadline instead of running under the end-to-end one executeRun derives: the kinds
// whose answer can be a stream, which shows by itself that it is alive from its first
// delta on (see runDeadlineFor).
func armsItsOwnDeadline(kind string) bool {
	return kind == chatRunKindTranscription || kind == chatRunKindSpeech
}

// runTimedOutMessage is the terminal error of a run its own deadline ended. A
// CODE, not prose: the frontend maps it to a localized label (errorLabelByCode),
// and it exists at all because the alternative -- the empty message a user
// cancel carries -- would tell the user they pressed Stop when they pressed
// nothing.
const runTimedOutMessage = "gateway.chat_run_timeout"

// chatRunCommitFailedMessage is finishRunWithParts' terminal code for a commit
// failure it cannot name more specifically than "the store write failed" --
// see commitFailureCode, which is the only place that returns it. A commit
// that exceeds chatRunCommitTimeout is NOT one of these: it has its own code,
// chatRunCommitTimeoutMessage.
const chatRunCommitFailedMessage = "gateway.chat_run_commit_failed"

// chatRunCommitTimeoutMessage is finishRunWithParts' terminal code for a
// commit that did not return within chatRunCommitTimeout: the store write took
// too long, which is a different thing to tell the user than the generic
// "the write failed, try again" -- the store is slow or wedged, and an
// immediate retry will likely meet the same wall. A CODE, not prose: the
// frontend maps it to a localized label (errorLabelByCode in format.ts), the
// same way it maps runTimedOutMessage. See commitFailureCode, which is the only
// place that returns it.
const chatRunCommitTimeoutMessage = "gateway.chat_run_commit_timeout"

// chatRunCommitTimeout bounds EVERY store write a run makes on a context of
// its own: the terminal commit (finishRunWithParts) and the periodic
// checkpoint (consumeRunStream). Both contexts are built fresh rather than
// inherited -- WithoutCancel for the commit, Background for the checkpoint --
// because neither write may be cancelled by the run whose progress it is
// recording; this bound is what stops "cannot be cancelled" from also meaning
// "can never end".
//
// BOTH sites, not just the commit, because the commit is not the only one
// that can strand a run. Everything that makes a run terminal -- run.finish,
// chatRunRegistry.retire -- is below the commit, so an unbounded commit that
// never returns leaves the run `running` forever: the spinner never stops,
// Stop answers OK and does nothing (the cancel cannot reach a context
// stripped of cancellation), and sending, saving and renaming that chat are
// 409 until the gateway restarts. A hung CHECKPOINT does exactly the same,
// one step earlier and more insidiously: the stop function startRunCheckpoints
// returns joins the checkpoint goroutine (wg.Wait) BEFORE its caller reaches the
// terminal step, so the commit and its bound are never even entered. Bounding only the
// commit would leave the wedge fully reachable and the claim below false.
//
// THE BOUND APPLIES TO TEXT RUNS TOO -- and text is in fact the EXPOSED kind
// here, not the protected one. finishRunWithParts is the one terminal step
// every kind shares, but only the executors that stream text checkpoint (the text
// run, and a transcription run whose answer is a stream): executeImageRun and
// executeAudioRun each make a single buffered request and have no periodic
// write at all. So a hung store write reaches a text run by two routes and an
// image or speech run by one.
// Either way, a commit or checkpoint that has not returned in 30 s is already
// pathological -- a text turn is kilobytes -- so there is nothing legitimate
// for the bound to cut short on either kind.
//
// Why 30 s. The write it must never interrupt is the largest one the store
// accepts: a whole chat document at portal.MaxChatContentBytes (4 MiB), gzipped
// and sealed, as one UPDATE. Compressing and sealing 4 MiB is tens of
// milliseconds; the round trip for a few MiB to PostgreSQL over a local socket
// or a LAN is well under a second even with fsync on a busy WAL -- so 30 s is
// roughly two orders of magnitude of headroom over the legitimate worst case
// and cannot plausibly fire for a write that is merely slow. In the other
// direction it is 20x shorter than the image and speech runs' own 10-minute
// deadlines (imageRunDeadline, speechRunDeadline, transcriptionRunDeadline) and equal to
// runEvictionDelay, the grace a terminal run already spends in the registry --
// so a wedged commit resolves inside a window the product already asks a user
// to wait, rather than the unbounded one that needs a restart.
//
// A package-level var, not a const, for the same reason runCheckpointInterval
// and imageRunDeadline are: the tests that prove a blocked store still reaches
// a terminal state -- one per bounded write -- have to shrink it.
var chatRunCommitTimeout = 30 * time.Second

// commitFailureIsChatGone reports whether a failed CommitAssistant's error
// means the chat itself no longer exists, rather than that the write to an
// existing chat failed. DELETE /chats/{id} cancels the chat's active run AND
// removes its row in the same request (handlePortalChatItem), so a run that
// was ALREADY ending "canceled" (from that same delete) can lose the race and
// see exactly this. For that specific combination it is not a loss to
// report: there is nothing left to persist FOR, and no one will ever read
// this chat's transcript again, so the caller leaves the run's own status
// unchanged rather than overriding it to "error" -- see the caller's own
// comment for why the check is also conditioned on status == "canceled" and
// not on this alone. store.ErrNotFound is the raw error every ChatByID
// implementation returns for a missing row; portal.ErrChatNotFound is
// writeAssistant's own mapping of the same fact when the row belongs to a
// different user.
func commitFailureIsChatGone(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, portal.ErrChatNotFound)
}

// commitFailureCode maps a failed CommitAssistant's error (once
// commitFailureIsChatGone has ruled out "the chat is gone") to the
// run-terminal code finishRunWithParts substitutes for the status/message the
// run was about to report. Three failures are named, because each tells the
// user something different from "try again":
//
//   - portal.ErrChatTooLarge is surfaced VERBATIM: it is a named, actionable
//     sentinel -- the frontend's label (errorChatTooLarge, i18n.ts) tells the
//     user that nothing was stored for this turn and to start a new chat,
//     which is a thread with the whole budget free. It deliberately does NOT
//     tell them to download the image: on this path the commit failed, so
//     finishRunWithParts withholds the parts from the terminal event and
//     there is no image on screen to save.
//   - portal.ErrChatBlobTooLarge is surfaced VERBATIM too: one blob of the
//     turn (an image, say) exceeds the per-blob ceiling, so retrying the same
//     request cannot succeed and "the write failed, try again" would be a lie
//     about why.
//   - context.DeadlineExceeded -- the commit outlived chatRunCommitTimeout --
//     becomes chatRunCommitTimeoutMessage: the store write took too long,
//     which is not the same as the store refusing it.
//
// An arbitrary store failure -- a driver error, a marshal failure -- is
// something the user cannot act on and therefore degrades to one generic,
// stable code (chatRunCommitFailedMessage) rather than reaching the browser as
// a raw Go error string.
func commitFailureCode(err error) string {
	switch {
	case errors.Is(err, portal.ErrChatTooLarge):
		return portal.ErrChatTooLarge.Error()
	case errors.Is(err, portal.ErrChatBlobTooLarge):
		return portal.ErrChatBlobTooLarge.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return chatRunCommitTimeoutMessage
	default:
		return chatRunCommitFailedMessage
	}
}

const runEvictionDelay = 30 * time.Second

// PrepareRunResult bundles the prepared history + settings from
// portal.PrepareChatRun for the executor.
type PrepareRunResult struct {
	History  []portal.ChatAPIMessage
	Settings portal.ChatRunSettings
	// Voice carries a voice run's extra inputs beyond the LLM leg's History/Settings
	// -- the ASR'd user text to persist on a true finalize, and the TTS leg's target
	// and voice/language settings. nil for every non-voice run, so no other path is
	// affected. See chat_runs_voice.go.
	Voice *voiceRunParams
}

func (r *ChatRun) statusValue() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// reserveRun atomically claims the single-active slot for a chat (and enforces
// the per-user cap) BEFORE any transcript mutation, so a rejected start commits
// nothing. It returns the reserved run and the context its executor will use.
// On rejection the freshly-created context is cancelled and nil is returned.
// The caller MUST either launchRun the reservation or releaseRun it.
//
// The context is deliberately UNBOUNDED here. A reservation predates
// PrepareChatRun, so the run's kind -- the only thing that decides whether it
// gets a deadline -- is not known yet, and guessing it at this point is exactly
// the race that forced run.kind under a mutex. executeRun applies the bound
// once the kind IS known (see runDeadlineFor). The returned cancel stays the
// registry's: releaseRun, cancelChat and handleCancelChatRun all still need it,
// and cancelling it also cancels the bounded child derived from it.
func (s *Server) reserveRun(owner auth.Token, chatID string) (*ChatRun, context.Context, error) {
	ctx, cancel := context.WithCancel(context.Background())
	run, err := s.ChatRuns.add(owner.UserID, chatID, cancel)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return run, ctx, nil
}

// launchRun starts the executor goroutine for a previously reserved run. The
// run's kind is stamped from the PREPARED settings (the pin PrepareChatRun
// forces, never the client's submitted value) and BEFORE the goroutine starts,
// so the 201 its caller then writes already describes the run the executor is
// about to make.
func (s *Server) launchRun(ctx context.Context, owner auth.Token, run *ChatRun, prep PrepareRunResult) {
	run.setKind(prep.Settings.Kind)
	go s.executeRun(ctx, owner, run, prep)
}

// releaseRun cancels a reserved-but-not-launched run's context and drops it from
// the registry, fully freeing the slot so a retry is not wrongly rejected. Only
// valid before launchRun starts the executor goroutine.
func (s *Server) releaseRun(run *ChatRun) {
	run.cancelContext()
	s.ChatRuns.remove(run)
}

// startChatRun registers a run and launches its executor goroutine. It is the
// reserve-then-launch shorthand used by direct callers/tests that have no
// separate prepare step to interleave.
func (s *Server) startChatRun(owner auth.Token, chatID string, prep PrepareRunResult) (*ChatRun, error) {
	run, ctx, err := s.reserveRun(owner, chatID)
	if err != nil {
		return nil, err
	}
	s.launchRun(ctx, owner, run, prep)
	return run, nil
}

func (s *Server) executeRun(ctx context.Context, owner auth.Token, run *ChatRun, prep PrepareRunResult) {
	defer func() {
		// Release the reservation's context now that the run is terminal. Its
		// cancel was previously only ever invoked on the release/cancel paths,
		// never on the normal terminal one, so a bounded run would have kept
		// its timer armed for the rest of the deadline. Everything that uses
		// the context (the loopback request) is done by here, and the terminal
		// commit no longer rides on it at all (see finishRun).
		run.cancelContext()
		// Evict after a grace period so late subscribers still see the terminal.
		time.AfterFunc(runEvictionDelay, func() { s.ChatRuns.remove(run) })
	}()

	// The bound is applied HERE rather than in reserveRun because this is the
	// first point at which the run's kind is known (it is the same value
	// launchRun just stamped on the run). Deriving it from the reservation's
	// context keeps cancellation intact -- Stop still cancels the parent, which
	// cancels this -- and the deferred cancel releases the timer on every
	// terminal path, including the ordinary success one.
	//
	// The transcription and speech kinds are bounded too (runDeadlineFor), but not
	// here: when they stream, their deadline is only the budget for the wait for the
	// first delta (a transcription's) or chunk (a speech run's), so their executors arm
	// it themselves and lift it there (executeTranscriptionRun, executeAudioRun). What
	// they answer without a stream is still bounded to its end by the same timer.
	if d, bounded := runDeadlineFor(prep.Settings.Kind); bounded && !armsItsOwnDeadline(prep.Settings.Kind) {
		var cancelDeadline context.CancelFunc
		ctx, cancelDeadline = context.WithTimeout(ctx, d)
		defer cancelDeadline()
	}

	// The image kind's executor is a different request against a different
	// endpoint with a different response shape, and it shares none of the SSE
	// machinery below (see chat_runs_images.go for why reusing any of it would
	// be dishonest). Branching before the chat body is built keeps the text
	// path byte-for-byte what it was.
	if prep.Settings.Kind == chatRunKindImage {
		s.executeImageRun(ctx, owner, run, prep)
		return
	}
	// The speech kind is the image kind's sibling in everything that matters here:
	// one buffered request to a different gateway endpoint, a binary response, no
	// deltas. See chat_runs_audio.go.
	if prep.Settings.Kind == chatRunKindSpeech {
		s.executeAudioRun(ctx, owner, run, prep)
		return
	}
	// The transcription kind is speech's mirror image: one request to a different
	// gateway endpoint -- multipart in, a transcript out -- answered either with one JSON
	// document or, for a model that streams, with an event stream of transcript deltas
	// that the run fills the turn in from. See chat_runs_transcription.go.
	if prep.Settings.Kind == chatRunKindTranscription {
		s.executeTranscriptionRun(ctx, owner, run, prep)
		return
	}
	// The voice kind is the one genuinely new chat-run behaviour (spec 5.4): a text
	// completion whose whole answer is then synthesized to speech, committed as one
	// assistant turn, and -- unlike every kind above -- persisted ONLY on an
	// un-cancelled finalize (the user turn with it), so a cancelled speculative run
	// stores nothing. See chat_runs_voice.go.
	if prep.Settings.Kind == chatRunKindVoice {
		s.executeVoiceRun(ctx, owner, run, prep)
		return
	}

	body, err := buildChatCompletionsBody(prep)
	if err != nil {
		s.finishRun(ctx, owner, run, "error", err.Error())
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.selfBaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		s.finishRun(ctx, owner, run, "error", err.Error())
		return
	}
	s.setRunLoopbackHeaders(req, owner, run, prep)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			// A deadline is NOT a cancel, and reporting it as one would be the
			// same silent conflation this feature refuses elsewhere: the user
			// pressed nothing.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.finishRun(context.Background(), owner, run, "error", runTimedOutMessage)
				return
			}
			s.finishRun(context.Background(), owner, run, "canceled", "")
			return
		}
		s.finishRun(ctx, owner, run, "error", err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Bounded the same way relayImagesUpstreamError bounds an error body
		// (images_handler.go): an error body has no reason to exceed it, and
		// this is a non-200 -- not the ordinary streamed 200 consumeRunStream
		// reads unbounded. upstreamErrorCode (chat_runs_images.go) pulls
		// error.code out of the gateway's own envelope; every code either
		// endpoint was built to return was previously discarded here in favor
		// of the flat "upstream status ..." string.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(s.captureMaxBytes)))
		s.finishRun(ctx, owner, run, "error", upstreamErrorCode(body, resp.Status))
		return
	}

	s.consumeRunStream(ctx, owner, run, resp)
}

// setRunLoopbackHeaders applies the header set EVERY loopback request a run
// makes must carry, whichever endpoint it targets. Shared by the chat hop and
// the images hop rather than copied: every header below is a property of "the
// run executor is calling the gateway on the user's behalf", not of the
// endpoint being called, and two copies would be two places for one of them to
// go missing (the run-as header alone covers billing, capture flags, the
// token's server override and its model override).
//
// The trusted-loopback pair authenticates the call as a token-less session
// principal on both hops -- but through two DIFFERENT helpers, and the
// difference is the point. /v1/chat/completions resolves it in
// requireWebAnyScope -> authenticateWeb, which also admits a browser session
// cookie; /v1/images/generations and /v1/images/edits resolve it in
// requireInternalOrBearerAnyScope -> authenticateInternalOrBearer, which is
// that ladder MINUS the cookie branch, so no logged-in browser can reach them.
// Only the loopback check itself is shared: both helpers call the same
// loopbackPrincipal (auth.go), so the secret comparison exists once.
//
// The session header is set to the chat id on every hop, and the extractor reads
// that explicit override BEFORE its per-endpoint switch (session_extract.go),
// so an image request is tagged as a chat session exactly like a chat one even
// though the images endpoints have no session signal of their own.
//
// Content-Type is application/json here, which every hop but two sends. The
// image EDIT hop and the transcription hop are multipart, and a multipart type
// carries the boundary of the writer that built the body, so only their callers
// can state it: generateImageTurn and generateTranscriptionTurn override this one
// header after calling this (chat_runs_images.go, chat_runs_transcription.go).
// Nothing else in the set varies with the endpoint, which is why there is no
// variant of this function for it.
//
// The chat's (self-healed, see portal.Service.PrepareChatRun) per-run server
// override rides as the same two headers the gateway's own applyServerOverride
// re-authorizes on every routed request (never trusting this value's
// provenance — see auth.go's doc on the two consts and applyServerOverride's
// doc in server.go). Precedence is TOKEN-FIRST: when the run-as token carries
// its own ServerOverride, that governs and this chat header is ignored (the
// chat UI locks its server-override controls to match); the chat header
// applies only when the run-as token has none. So sending it unconditionally
// here is safe. It matters on the images path too: that endpoint runs the same
// inferencePreflight, so applyServerOverride reads these headers there as well,
// and omitting them would silently ignore an image thread's own override.
func (s *Server) setRunLoopbackHeaders(req *http.Request, owner auth.Token, run *ChatRun, prep PrepareRunResult) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeaderName, "1")
	req.Header.Set(internalAuthHeaderName, s.internalAuthSecret)
	req.Header.Set(internalUserHeaderName, owner.UserID)
	req.Header.Set(sessionHeaderName, run.ChatID)
	if prep.Settings.RunAsTokenID != "" {
		req.Header.Set(runAsHeaderName, prep.Settings.RunAsTokenID)
	}
	if prep.Settings.ServerOverride != "" {
		req.Header.Set(serverOverrideHeaderName, prep.Settings.ServerOverride)
		if prep.Settings.ServerOverrideForceUnreachable {
			req.Header.Set(serverOverrideForceHeaderName, "1")
		} else {
			req.Header.Set(serverOverrideForceHeaderName, "0")
		}
	}
}

// startRunCheckpoints starts the run's periodic pending-checkpoint write -- every
// runCheckpointInterval the text buffered so far is stored as the chat's trailing
// pending turn -- and returns the function that stops it. The stop function signals the
// writer AND waits for any in-flight CheckpointAssistant write to complete, so the
// caller's terminal commit is deterministically the last writer to the transcript.
// Without that join, a checkpoint's read-modify-write could land after the commit and
// leave the trailing assistant message stuck at "pending". It is safe to call more than
// once.
//
// Shared by every executor that streams text into the run's buffer: consumeRunStream
// (the chat-completions parser) and consumeTranscriptionStream (the transcription
// parser) differ in what they read, not in how the progress is persisted.
func (s *Server) startRunCheckpoints(owner auth.Token, run *ChatRun) (stop func()) {
	ticker := time.NewTicker(runCheckpointInterval)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // periodic checkpoint
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				reasoning, content := run.buffered()
				m := run.currentMetrics()
				// BOUNDED by the same chatRunCommitTimeout the terminal
				// commit uses, and for the same reason -- this write can
				// strand a run just as thoroughly. The stop function joins this
				// goroutine (wg.Wait) BEFORE its caller reaches
				// finishRunWithParts, so a checkpoint that never returns means
				// the terminal commit is never even entered and its bound
				// cannot help: the run stays `running`, its per-chat slot stays
				// held, and Stop is powerless because context.Background() is
				// nobody's to cancel. That made the hang a hazard of the runs
				// that stream text -- executeImageRun has no checkpoint at all
				// -- which is the opposite of where the risk looks like it
				// should be, and it is why "the bound makes a hung store
				// write terminal rather than permanent" is only true with
				// this call bounded too.
				//
				// Still context.Background() underneath, not the run's ctx:
				// a checkpoint records progress that has ALREADY happened, so
				// a cancel or a firing deadline must not erase it any more
				// than it may erase the terminal commit. The error is
				// discarded exactly as before -- a lost checkpoint is
				// recoverable by the next tick or by the commit, so a
				// deadline here is not news.
				checkpointCtx, cancelCheckpoint := context.WithTimeout(context.Background(), chatRunCommitTimeout)
				_ = s.Portal.CheckpointAssistant(checkpointCtx, owner, run.ChatID, portal.AssistantTurn{
					Reasoning: reasoning, Content: content, TTFTMs: m.TTFTMs, ReasoningMs: m.ReasoningMs,
					CharsPerSecond: m.CharsPerSecond, TokensPerSecond: m.TokensPerSecond,
				})
				cancelCheckpoint()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			ticker.Stop()
			close(done)
			wg.Wait()
		})
	}
}

// runStreamTimings holds what the live and the final rates of a text run are measured
// from: when the run's stream began to be consumed, when its first visible content and
// its first reasoning arrived (zero until they do), and the completion-token count of
// the terminal usage chunk.
type runStreamTimings struct {
	start          time.Time
	firstContentAt time.Time
	reasoningStart time.Time
	outputTokens   int
}

// observeDelta handles one delta event of a text run's stream: it stamps the first
// reasoning and the first content (the latter is the turn's time to first token, and
// the reasoning time up to it), publishes the delta into the run, and refreshes the
// live chars/s once there is visible content to measure.
func (t *runStreamTimings) observeDelta(run *ChatRun, ev sseDeltaEvent) {
	if ev.Reasoning != "" && t.reasoningStart.IsZero() {
		t.reasoningStart = time.Now()
	}
	if ev.Content != "" && t.firstContentAt.IsZero() {
		t.firstContentAt = time.Now()
		m := run.currentMetrics()
		m.TTFTMs = time.Since(t.start).Milliseconds()
		if !t.reasoningStart.IsZero() {
			m.ReasoningMs = t.firstContentAt.Sub(t.reasoningStart).Milliseconds()
		}
		run.setMetrics(m)
	}
	run.publish(ev)
	if !t.firstContentAt.IsZero() {
		_, content := run.buffered()
		// chars/s, live: RUNES (not len's bytes), floored (issue #56).
		if r := flooredRate(utf8.RuneCountInString(content), time.Since(t.firstContentAt)); r > 0 {
			m := run.currentMetrics()
			m.CharsPerSecond = r
			run.setMetrics(m)
		}
	}
}

// recordFinalRates writes the run's final rates (issue #56) once its stream has ended.
// It must be called after the checkpoint goroutine has stopped, so that this is the
// last metrics write. Both rates are floored, but over DIFFERENT windows, because
// their numerators cover different spans:
//   - chars/s: the visible answer's runes over the CONTENT window
//     (firstContentAt -> now). `content` excludes reasoning text, so its
//     window must too, or the rate understates the answer's real speed.
//   - tokens/s: the upstream's completion_tokens over the FULL GENERATION
//     window (first token of any kind -> now). completion_tokens includes
//     reasoning tokens (see internal/inference/types.go), so anchoring on
//     firstContentAt would divide a reasoning-inclusive count by a
//     reasoning-excluding window and inflate the rate several-fold on
//     reasoning turns. reasoningStart is the first reasoning delta.
//
// A run that never produced content has no window and records no rate.
func (t *runStreamTimings) recordFinalRates(run *ChatRun) {
	if t.firstContentAt.IsZero() {
		return
	}
	now := time.Now()
	_, content := run.buffered()
	m := run.currentMetrics()
	m.CharsPerSecond = flooredRate(utf8.RuneCountInString(content), now.Sub(t.firstContentAt))
	genStart := t.firstContentAt
	if !t.reasoningStart.IsZero() && t.reasoningStart.Before(t.firstContentAt) {
		genStart = t.reasoningStart
	}
	m.TokensPerSecond = flooredRate(t.outputTokens, now.Sub(genStart))
	run.setMetrics(m)
}

// runStreamReadFailure maps the read error that cut a text run's stream short to the
// run's terminal (status, message): a deadline is the run's own timeout, a cancel is
// the user's Stop (the empty message the UI reads as such), and anything else is the
// read error itself.
func runStreamReadFailure(ctx context.Context, err error) (status, errMsg string) {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// The other half of the same conflation: once the upstream has
		// answered 200 the deadline lands here, as a read error on a
		// cancelled request, rather than on the Do above.
		//
		// CURRENTLY UNREACHABLE, AND DELIBERATELY KEPT. Only the image,
		// speech and transcription kinds are bounded (runDeadlineFor) and none
		// of them ever enters consumeRunStream: image and speech have no
		// stream to consume, and a transcription run reads its event stream
		// through consumeTranscriptionStream, which maps an ended context
		// itself (runContextOutcome) instead of calling this. The
		// reservation's context is a plain WithCancel over
		// context.Background(), so no deadline reaches a text run from
		// the HTTP request either. Bounding the text kind, or adding a
		// future streaming kind that is bounded, makes this live again,
		// and on that day the conflation it exists to prevent would
		// otherwise return silently: a user who pressed nothing, told
		// they pressed Stop.
		//
		// No test can drive it THROUGH consumeRunStream without first
		// making the branch reachable, so the mapping is pinned on this
		// function itself (TestRunStreamReadFailure). Do not delete
		// this as dead weight. The live equivalent is the body-read
		// branch in chat_runs_images.go, pinned by
		// TestRunDeadlineMidResponseIsNotACancelEither.
		return "error", runTimedOutMessage
	case ctx.Err() != nil:
		return "canceled", ""
	default:
		return "error", err.Error()
	}
}

// consumeRunStream reads the loopback SSE, publishing deltas, computing metrics,
// checkpointing every runCheckpointInterval, and committing on terminal.
func (s *Server) consumeRunStream(ctx context.Context, owner auth.Token, run *ChatRun, resp *http.Response) {
	stopCheckpoints := s.startRunCheckpoints(owner, run)
	defer stopCheckpoints()

	timings := runStreamTimings{start: time.Now()}
	status, errMsg := "completed", ""

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		ev, kind := parseChatSSELine(scanner.Text())
		switch kind {
		case sseDone:
			goto finish
		case sseError:
			status, errMsg = "error", ev.ErrMsg
			goto finish
		case sseDelta:
			timings.observeDelta(run, ev)
		case sseUsage:
			// The terminal usage chunk's exact completion-token count, used for
			// the real tokens/sec computed at finish (issue #56).
			timings.outputTokens = ev.OutputTokens
		}
	}
	if err := scanner.Err(); err != nil {
		status, errMsg = runStreamReadFailure(ctx, err)
	}
finish:
	// Stop the checkpoint goroutine AND wait for any in-flight
	// CheckpointAssistant("pending") write to complete before committing, so
	// CommitAssistant is deterministically the last writer to the transcript (see
	// startRunCheckpoints).
	stopCheckpoints()
	// Final rates (issue #56), computed after the checkpoint goroutine has
	// stopped so this is the last metrics write.
	timings.recordFinalRates(run)
	s.finishRun(context.Background(), owner, run, status, errMsg)
}

func (r *ChatRun) currentMetrics() runMetrics {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metrics
}

// finishRun commits the final assistant turn (mapped status) and marks the run
// terminal. The persisted status uses the transcript vocabulary
// (complete/error/canceled).
func (s *Server) finishRun(ctx context.Context, owner auth.Token, run *ChatRun, status, errMsg string) {
	s.finishRunWithParts(ctx, owner, run, status, errMsg, nil, false)
}

// finishRunWithParts is finishRun for a run whose output is NOT the streamed
// text buffer: an image run commits its generated image(s), and a speech run
// its one audio part, and a transcription run its transcript as one text part, as the turn's structured content instead
// (portal.AssistantTurn.ContentParts, which is written as the message's
// `content` when it is non-empty). parts is nil for every text run and on every
// failing image, speech or transcription run, which is byte-for-byte the
// behaviour finishRun had before this parameter existed.
//
// The parts also ride on the run's TERMINAL EVENT, but only once the commit
// has actually succeeded -- see runEvent.ContentParts and `committed` below.
// That is what lets the browser render the stored image from the `done` it is
// already handed, instead of depending on a refetch of the whole
// (multi-megabyte) document to discover a turn the event told it nothing about.
//
// Keeping ONE commit function rather than a second one for images (and for
// speech) is what keeps the retire/finish/log bookkeeping below
// single-sourced: a run's terminal step is the same step whatever it produced.
// audioStreamed is whether a SPEECH run actually streamed its synthesis through to the
// client (it took the consumeSpeechStream branch). It is always false for a text, image
// or transcription run, and it rides onto the committed turn only for a speech run (the
// run's pinned kind), where the audio answer lifecycle (#281) reads it -- see
// portal.AssistantTurn.AudioStreamed.
func (s *Server) finishRunWithParts(ctx context.Context, owner auth.Token, run *ChatRun, status, errMsg string, parts json.RawMessage, audioStreamed bool) {
	// The commit must outlive the deadline that ended the run: this is called
	// with the run's OWN ctx on every failing path (the two
	// request-construction failures, the Do failure and the non-200 on the
	// text path; all of them on the image, speech and transcription paths, which
	// each have a single terminal call site), so on a timeout the ctx is ALREADY expired
	// and the commit below would be cancelled before it wrote -- losing the turn
	// instead of recording why it ended. Same idiom as
	// benchmark_vram_runner.go:236.
	//
	// It must not, however, be UNBOUNDED: everything that makes this run
	// terminal (run.finish, retire) is below the commit, so a store write
	// that never returns strands the run -- and, since this branch refuses
	// PUT /chats/{id} while a run is active, the whole chat with it. The
	// bound is therefore FRESH rather than inherited: WithoutCancel first
	// (the run's own expired deadline still cannot reach the commit), then a
	// new deadline of our own on top. See chatRunCommitTimeout for the value
	// and for why it covers text runs as well.
	commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), chatRunCommitTimeout)
	defer cancelCommit()
	reasoning, content := run.buffered()
	m := run.currentMetrics()
	persistStatus := map[string]string{"completed": "complete", "error": "error", "canceled": "canceled"}[status]
	if persistStatus == "" {
		persistStatus = "complete"
	}
	// A failed terminal commit leaves the trailing assistant message stuck at
	// "pending" (or, on the memory/store paths that never wrote one, leaves no
	// turn at all) -- so a later restart would infer a false "interrupted", and
	// the browser would be told a turn succeeded that was never durably saved.
	// That was tolerable while every turn was a few KB of text; an inline image
	// routinely approaches the chat store's whole-document cap
	// (MaxChatContentBytes, portal/service_chats.go), so this is no longer a
	// theoretical failure mode. Log it (still worth knowing about) AND override
	// the run's own terminal status/message to "error" with a mapped code, so
	// the browser is told the truth regardless of what status the run was about
	// to report -- UNLESS status is ALREADY "canceled" and the chat itself is
	// simply gone (commitFailureIsChatGone): DELETE /chats/{id} cancels this
	// run and removes its row in the same request, and a canceled run's
	// commit can lose that race. That specific combination is not a loss to
	// report -- the chat is gone, so the run's own "canceled" (from the
	// delete's own cancellation) stands unchanged.
	//
	// The status check matters: the invariant this task exists to establish
	// is that a "completed" run never survives a failed store write, and a
	// DELETE landing AFTER the stream ended but BEFORE the commit runs would
	// otherwise hit commitFailureIsChatGone too, for a run that was NOT
	// canceled -- reporting success with nothing stored, the exact defect
	// this task closes. "canceled" is therefore load-bearing, not merely a
	// hint at why the error occurred.
	//
	// committed is what the terminal event may claim was STORED. It starts as
	// the parts this call was asked to persist and is cleared the moment the
	// write fails, so the browser is never handed an image to render for a
	// turn the store refused -- that is the "rendered and then vanished on
	// reload" loss in its other direction, and it is precisely the case
	// (portal.chat_too_large) where the user is told to start a new chat.
	committed := parts
	// A speech run's answer is the only one the audio answer lifecycle (#281) acts on
	// at commit: AudioAnswer scopes the N=0 "do not store" rules and the abort marker
	// to it, read from the run's pinned kind so the UI never describes a turn the
	// executor did not run. audioStreamed is meaningful only with it.
	audioAnswer := run.kindValue() == chatRunKindSpeech
	if err := s.Portal.CommitAssistant(commitCtx, owner, run.ChatID, portal.AssistantTurn{
		Reasoning: reasoning, Content: content, TTFTMs: m.TTFTMs, ReasoningMs: m.ReasoningMs,
		CharsPerSecond: m.CharsPerSecond, TokensPerSecond: m.TokensPerSecond,
		ContentParts:  parts,
		AudioAnswer:   audioAnswer,
		AudioStreamed: audioStreamed,
	}, persistStatus); err != nil {
		log.Printf("chat run %s: commit assistant turn failed: %v", run.ID, err)
		committed = nil
		if status != "canceled" || !commitFailureIsChatGone(err) {
			status, errMsg = "error", commitFailureCode(err)
		}
	}
	run.finish(status, errMsg, committed)
	// Free the per-chat/cap slot immediately on terminal so the chat's next turn
	// (and the user's next chat) is not blocked during the 30s eviction grace;
	// the run stays reachable by id for late terminal snapshots (see retire).
	s.ChatRuns.retire(run)
}

func buildChatCompletionsBody(prep PrepareRunResult) ([]byte, error) {
	payload := map[string]any{
		"model":    prep.Settings.Model,
		"messages": prep.History,
		"stream":   true,
		// Ask our own loopback for the terminal usage chunk so the run can
		// compute a real tokens/sec (issue #56). This is our body, not anything
		// the user sent; the client-facing usage chunk is gated on IncludeUsage
		// (inference_complete.go), which stream_options.include_usage sets.
		"stream_options": map[string]any{"include_usage": true},
	}
	if prep.Settings.Temperature != 0 {
		payload["temperature"] = prep.Settings.Temperature
	}
	if prep.Settings.MaxTokens > 0 {
		payload["max_tokens"] = prep.Settings.MaxTokens
	}
	if prep.Settings.ReasoningEffort != "" {
		payload["reasoning_effort"] = prep.Settings.ReasoningEffort
	}
	return json.Marshal(payload)
}

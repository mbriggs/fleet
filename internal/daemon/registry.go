package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mbriggs/fleet/internal/fleet"
)

var errMaxConcurrentSessions = errors.New("maximum concurrent sessions reached")

const (
	maxConcurrentSessions     = 16
	maxAskWaitSecs            = 600
	maxMessageBytes           = 16 * 1024
	maxQuestionOptions        = 20
	maxQuestionOptionChars    = 200
	maxNotifPerSession        = 50
	maxAskPerSession          = 20
	maxMetricsPerSession      = 200
	maxArtifactsPerSession    = 50
	maxMemoryWritesPerSession = 30
	webAuthNonceTTL           = 30 * time.Second
	maxWebAuthNonces          = 64
	eventBusSubBuffer         = 512
)

type queuedAnswer struct {
	QuestionID   fleet.QuestionID
	QuestionBody string
	Answer       string
	ToolApproval *fleet.ToolApprovalMeta
}

type activeSessionHandle struct {
	ctrl            *SessionController
	parkingQuestion *fleet.QuestionID
	pendingAnswer   *queuedAnswer
}

type sessionQuota struct {
	notifications uint32
	asks          uint32
	metrics       uint32
	artifacts     uint32
	reports       uint32
	memoryWrites  uint32
}

type quotaKind int

const (
	quotaNotify quotaKind = iota
	quotaAsk
	quotaMetric
	quotaArtifact
	quotaReport
	quotaMemoryWrite
)

type queueKey struct {
	agentID   fleet.AgentID
	routineID string // "" when agent-level
}

type queueSlotEntry struct {
	sem     chan struct{} // buffered(1)
	waiters int
}

// sessionRegistry owns in-memory live session coordination state.
// Lock ordering invariant (when acquiring multiple locks):
//
//	waitersMu -> sessionsMu
//
// Never hold any registry lock across SQLite calls, outbound HTTP, or blocking channel sends.
type sessionRegistry struct {
	waitersMu     sync.Mutex
	inlineWaiters map[fleet.QuestionID]chan string

	sessionsMu sync.Mutex
	active     map[fleet.SessionID]*activeSessionHandle
	cleanups   map[fleet.SessionID]*SessionController
	quotas     map[fleet.SessionID]*sessionQuota

	pgidsMu sync.RWMutex
	pgids   map[fleet.SessionID]int32

	tokensMu sync.RWMutex
	tokens   map[string]fleet.SessionAuth

	queuesMu sync.Mutex
	queues   map[queueKey]*queueSlotEntry

	dispatchMu  sync.Mutex
	dispatchers map[fleet.AgentID]*sync.Mutex

	threadDispatchMu  sync.Mutex
	threadDispatchers map[fleet.ThreadID]*sync.Mutex

	noncesMu sync.Mutex
	nonces   map[string]time.Time
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{
		inlineWaiters:     map[fleet.QuestionID]chan string{},
		active:            map[fleet.SessionID]*activeSessionHandle{},
		cleanups:          map[fleet.SessionID]*SessionController{},
		quotas:            map[fleet.SessionID]*sessionQuota{},
		pgids:             map[fleet.SessionID]int32{},
		tokens:            map[string]fleet.SessionAuth{},
		queues:            map[queueKey]*queueSlotEntry{},
		dispatchers:       map[fleet.AgentID]*sync.Mutex{},
		threadDispatchers: map[fleet.ThreadID]*sync.Mutex{},
		nonces:            map[string]time.Time{},
	}
}

func (r *sessionRegistry) lockAgentDispatch(agentID fleet.AgentID) func() {
	r.dispatchMu.Lock()
	mu, ok := r.dispatchers[agentID]
	if !ok {
		mu = &sync.Mutex{}
		r.dispatchers[agentID] = mu
	}
	r.dispatchMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (r *sessionRegistry) lockThreadDispatch(threadID fleet.ThreadID) func() {
	r.threadDispatchMu.Lock()
	mu, ok := r.threadDispatchers[threadID]
	if !ok {
		mu = &sync.Mutex{}
		r.threadDispatchers[threadID] = mu
	}
	r.threadDispatchMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// reserveSlot atomically enforces the global 16-session cap BEFORE any DB insert/update.
func (r *sessionRegistry) reserveSlot(sid fleet.SessionID, ctrl *SessionController) error {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	if r.cleanups[sid] != nil {
		return fleet.Conflict("expired lane cleanup in progress")
	}
	if _, exists := r.active[sid]; exists {
		return fleet.Conflict(fmt.Sprintf("session '%s' is already executing", sid))
	}
	if len(r.active) >= maxConcurrentSessions {
		return &fleet.Error{
			Kind:    fleet.ErrConflict,
			Message: fmt.Sprintf("conflict: maximum concurrent sessions (%d) reached", maxConcurrentSessions),
			Cause:   errMaxConcurrentSessions,
		}
	}
	r.active[sid] = &activeSessionHandle{ctrl: ctrl}
	return nil
}

// Cleanup excludes resume of the same session without taking execution capacity.
func (r *sessionRegistry) reserveCleanup(sid fleet.SessionID, ctrl *SessionController) bool {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	if r.active[sid] != nil || r.cleanups[sid] != nil {
		return false
	}
	r.cleanups[sid] = ctrl
	return true
}

func (r *sessionRegistry) releaseSlot(sid fleet.SessionID) {
	r.sessionsMu.Lock()
	delete(r.active, sid)
	delete(r.cleanups, sid)
	delete(r.quotas, sid)
	r.sessionsMu.Unlock()
}

func (r *sessionRegistry) getController(sid fleet.SessionID) *SessionController {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	if h, ok := r.active[sid]; ok {
		return h.ctrl
	}
	return r.cleanups[sid]
}

func (r *sessionRegistry) cancelAll() {
	r.sessionsMu.Lock()
	ctrls := make([]*SessionController, 0, len(r.active))
	for _, h := range r.active {
		ctrls = append(ctrls, h.ctrl)
	}
	r.sessionsMu.Unlock()
	for _, c := range ctrls {
		c.RequestCancel()
	}
}

func (r *sessionRegistry) cleanupSession(sid fleet.SessionID, finalStatus fleet.SessionStatus) *queuedAnswer {
	r.sessionsMu.Lock()
	var qa *queuedAnswer
	var ctrl *SessionController
	if h, ok := r.active[sid]; ok {
		qa = h.pendingAnswer
		ctrl = h.ctrl
		delete(r.active, sid)
	}
	delete(r.quotas, sid)
	r.sessionsMu.Unlock()

	r.clearPGID(sid)
	r.revokeSessionTokens(sid)
	if ctrl != nil {
		ctrl.Finish(finalStatus)
	}
	return qa
}

func (r *sessionRegistry) isParkingForQuestion(sid fleet.SessionID) bool {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	h, ok := r.active[sid]
	return ok && h.parkingQuestion != nil
}

func (r *sessionRegistry) checkQuota(sid fleet.SessionID, kind quotaKind) error {
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	q, ok := r.quotas[sid]
	if !ok {
		q = &sessionQuota{}
		r.quotas[sid] = q
	}
	var counter *uint32
	var limit uint32
	var label string
	switch kind {
	case quotaNotify:
		counter, limit, label = &q.notifications, maxNotifPerSession, "notifications"
	case quotaAsk:
		counter, limit, label = &q.asks, maxAskPerSession, "questions"
	case quotaMetric:
		counter, limit, label = &q.metrics, maxMetricsPerSession, "metrics"
	case quotaArtifact:
		counter, limit, label = &q.artifacts, maxArtifactsPerSession, "artifacts"
	case quotaReport:
		counter, limit, label = &q.reports, 100, "reports"
	case quotaMemoryWrite:
		counter, limit, label = &q.memoryWrites, maxMemoryWritesPerSession, "memory writes"
	}
	if *counter >= limit {
		return fleet.Forbidden(fmt.Sprintf("session exceeded per-session quota of %d %s", limit, label))
	}
	*counter++
	return nil
}

func (r *sessionRegistry) setPGID(sid fleet.SessionID, pgid int32) {
	r.pgidsMu.Lock()
	r.pgids[sid] = pgid
	r.pgidsMu.Unlock()
}

func (r *sessionRegistry) clearPGID(sid fleet.SessionID) {
	r.pgidsMu.Lock()
	delete(r.pgids, sid)
	r.pgidsMu.Unlock()
}

func (r *sessionRegistry) isActivePGID(pgid int32) bool {
	if pgid <= 1 {
		return false
	}
	r.pgidsMu.RLock()
	defer r.pgidsMu.RUnlock()
	for _, p := range r.pgids {
		if p == pgid {
			return true
		}
	}
	return false
}

func (r *sessionRegistry) issueSessionToken(auth fleet.SessionAuth) string {
	// Strip dashes to match `flt_<simple_uuid>` format.
	token := "flt_" + hexUUID()
	r.tokensMu.Lock()
	r.tokens[token] = auth
	r.tokensMu.Unlock()
	return token
}

func hexUUID() string {
	u := uuid.New()
	return hex.EncodeToString(u[:])
}

func (r *sessionRegistry) authenticateToken(token string) (fleet.SessionAuth, bool) {
	r.tokensMu.RLock()
	defer r.tokensMu.RUnlock()
	auth, ok := r.tokens[token]
	return auth, ok
}

func (r *sessionRegistry) revokeSessionTokens(sid fleet.SessionID) {
	r.tokensMu.Lock()
	for tok, auth := range r.tokens {
		if auth.SessionID == sid {
			delete(r.tokens, tok)
		}
	}
	r.tokensMu.Unlock()
}

func (r *sessionRegistry) registerInlineWaiter(qid fleet.QuestionID) chan string {
	ch := make(chan string, 1)
	r.waitersMu.Lock()
	r.inlineWaiters[qid] = ch
	r.waitersMu.Unlock()
	return ch
}

func (r *sessionRegistry) removeInlineWaiter(qid fleet.QuestionID) bool {
	r.waitersMu.Lock()
	_, existed := r.inlineWaiters[qid]
	delete(r.inlineWaiters, qid)
	r.waitersMu.Unlock()
	return existed
}

// transitionAskToParking atomically removes qid from inlineWaiters and marks the session
// as parking (holding waitersMu -> sessionsMu in fixed order).
// Returns (answeredInRace, ctrlToPark).
func (r *sessionRegistry) transitionAskToParking(qid fleet.QuestionID, sid *fleet.SessionID) (bool, *SessionController) {
	r.waitersMu.Lock()
	defer r.waitersMu.Unlock()

	_, existed := r.inlineWaiters[qid]
	delete(r.inlineWaiters, qid)
	if !existed {
		return true, nil
	}
	if sid == nil {
		return false, nil
	}

	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	h, ok := r.active[*sid]
	if !ok {
		return false, nil
	}
	if h.ctrl.Signal().Kind >= ControlGuardrailExceeded {
		return false, nil
	}
	qCopy := qid
	h.parkingQuestion = &qCopy
	return false, h.ctrl
}

// deliverAnswer atomically delivers an answer inline OR queues it onto a Parking session
// waiting on this exact question (fixed lock order waitersMu -> sessionsMu).
// Returns true if handled inline or queued onto an active Parking session.
func (r *sessionRegistry) deliverAnswer(qid fleet.QuestionID, sid *fleet.SessionID, body, answer string, approval *fleet.ToolApprovalMeta) bool {
	r.waitersMu.Lock()
	defer r.waitersMu.Unlock()

	if ch, ok := r.inlineWaiters[qid]; ok {
		delete(r.inlineWaiters, qid)
		select {
		case ch <- answer:
			return true
		default:
		}
	}
	if sid != nil {
		r.sessionsMu.Lock()
		h, ok := r.active[*sid]
		if ok && h.parkingQuestion != nil && *h.parkingQuestion == qid {
			h.pendingAnswer = &queuedAnswer{
				QuestionID:   qid,
				QuestionBody: body,
				Answer:       answer,
				ToolApproval: approval,
			}
			r.sessionsMu.Unlock()
			return true
		}
		r.sessionsMu.Unlock()
	}
	return false
}

func (r *sessionRegistry) acquireQueueSlot(ctx context.Context, agentID fleet.AgentID, routineID *fleet.RoutineID) (func(), bool) {
	k := queueKey{agentID: agentID}
	if routineID != nil {
		k.routineID = string(*routineID)
	}
	r.queuesMu.Lock()
	entry, ok := r.queues[k]
	if !ok {
		entry = &queueSlotEntry{sem: make(chan struct{}, 1)}
		r.queues[k] = entry
	}
	entry.waiters++
	r.queuesMu.Unlock()

	select {
	case entry.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.sem
				r.queuesMu.Lock()
				entry.waiters--
				if entry.waiters == 0 {
					delete(r.queues, k)
				}
				r.queuesMu.Unlock()
			})
		}, true
	case <-ctx.Done():
		r.queuesMu.Lock()
		entry.waiters--
		if entry.waiters == 0 {
			delete(r.queues, k)
		}
		r.queuesMu.Unlock()
		return nil, false
	}
}

func (r *sessionRegistry) issueWebAuthNonce() (string, error) {
	now := time.Now()
	r.noncesMu.Lock()
	defer r.noncesMu.Unlock()
	for k, exp := range r.nonces {
		if !exp.After(now) {
			delete(r.nonces, k)
		}
	}
	if len(r.nonces) >= maxWebAuthNonces {
		return "", fleet.Conflict("too many pending dashboard auth nonces; try again shortly")
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fleet.InternalErr("generating auth nonce", err)
	}
	nonce := hex.EncodeToString(buf)
	r.nonces[nonce] = now.Add(webAuthNonceTTL)
	return nonce, nil
}

func (r *sessionRegistry) consumeWebAuthNonce(nonce string) bool {
	now := time.Now()
	r.noncesMu.Lock()
	defer r.noncesMu.Unlock()
	for k, exp := range r.nonces {
		if !exp.After(now) {
			delete(r.nonces, k)
		}
	}
	exp, ok := r.nonces[nonce]
	if !ok {
		return false
	}
	delete(r.nonces, nonce)
	return exp.After(now)
}

// EventBus is a non-blocking fan-out broadcaster for DomainEvents.
type EventBus struct {
	mu     sync.RWMutex
	nextID uint64
	subs   map[uint64]chan fleet.DomainEvent
}

func newEventBus() *EventBus {
	return &EventBus{subs: map[uint64]chan fleet.DomainEvent{}}
}

func (b *EventBus) Subscribe() (<-chan fleet.DomainEvent, func()) {
	ch := make(chan fleet.DomainEvent, eventBusSubBuffer)
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.subs[id] = ch
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

func (b *EventBus) Publish(ev fleet.DomainEvent) {
	b.mu.RLock()
	for _, ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Drop on slow consumer; never block daemon state transitions.
		}
	}
	b.mu.RUnlock()
}

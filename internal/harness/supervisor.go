package harness

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent0ai/spynel/internal/core"
)

const (
	maxPendingControls  = 8
	controlDedupeWindow = time.Minute
)

var errProviderShutdownPending = errors.New("previous provider shutdown was not confirmed; waiting for cleanup")

// Supervisor keeps the rest of Spynel provider-neutral while allowing the
// selected harness to be replaced at runtime. It only swaps an idle harness;
// active turns retain their original process and session semantics.
type Supervisor struct {
	registry *Registry

	operationMu       sync.Mutex
	mu                sync.RWMutex
	ctx               context.Context
	config            HarnessConfig
	current           Harness
	startErr          error
	active            map[string]int
	pending           map[string][]pendingSend
	controlEmit       map[string]core.Emit
	controls          map[string]*controlState
	seenControl       map[string]map[string]time.Time
	controlGeneration map[string]uint64
	controlOpsMu      sync.Mutex
	controlOps        map[string]*operationGate
	ready             chan struct{}
	closed            bool
	processStartGuard func() error
	processOwner      processOwnership
	closing           Harness
	recovering        bool
	reviving          bool
	revivalAttempt    time.Time
}

// revivalInterval rate-limits background provider revival attempts.
const revivalInterval = 30 * time.Second

type pendingSend struct {
	prompt          string
	message         string
	messages        []string
	emit            core.Emit
	control         *controlState
	preserveEmitter bool
	generation      uint64
	release         []core.Emit
	terminal        *core.Event
	reserveTurn     func() bool
}

type controlState struct {
	id                  string
	continuationPrompt  string
	validate            func() bool
	prepareContinuation func() bool
	reserveProviderTurn func() bool
	runContinuation     func(func()) error
	continued           bool
}

// The zero value is ready for use by both session and worker operations.
type operationGate struct {
	once  sync.Once
	token chan struct{}
}

func (o *operationGate) Lock()   { _ = o.LockContext(context.Background()) }
func (o *operationGate) Unlock() { o.token <- struct{}{} }

func (o *operationGate) LockContext(ctx context.Context) error {
	o.once.Do(func() {
		o.token = make(chan struct{}, 1)
		o.token <- struct{}{}
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.token:
		// Cancellation can win at the same time the session becomes available.
		if err := ctx.Err(); err != nil {
			o.Unlock()
			return err
		}
		return nil
	}
}

func NewSupervisor(registry *Registry, cfg HarnessConfig) *Supervisor {
	return &Supervisor{
		registry: registry, config: cfg, active: map[string]int{}, pending: map[string][]pendingSend{},
		controlEmit: map[string]core.Emit{}, controls: map[string]*controlState{}, seenControl: map[string]map[string]time.Time{},
		controlGeneration: map[string]uint64{}, controlOps: map[string]*operationGate{},
		ready: make(chan struct{}, 1),
	}
}

func (s *Supervisor) HarnessConfig() HarnessConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config
}

// CommitModel atomically orders persistence and future dispatch snapshots.
// It deliberately does not replace the running harness: already-admitted work
// retains the model captured by its dispatch, while snapshots taken after the
// commit returns observe model.
func (s *Supervisor) CommitModel(model string, commit func() error) error {
	cfg := s.HarnessConfig()
	selection := InferenceSelection{Model: model, Effort: cfg.Effort, LegacyEffort: cfg.LegacyEffort, ServiceMode: cfg.ServiceMode}
	return s.CommitInference(selection, commit)
}

// CommitInference atomically orders persistence and all future inference
// snapshots. Already-admitted provider work retains its captured selection.
func (s *Supervisor) CommitInference(selection InferenceSelection, commit func() error) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("harness supervisor is closed")
	}
	if s.current != nil {
		if _, ok := s.current.(InferenceDispatcher); !ok {
			_, legacy := s.current.(ModelDispatcher)
			if !legacy || selection.Effort != s.config.Effort || selection.ServiceMode != s.config.ServiceMode {
				return errors.New("the active harness does not support forward-looking inference changes")
			}
		}
	}
	if commit == nil {
		return errors.New("model configuration commit is unavailable")
	}
	if err := commit(); err != nil {
		return err
	}
	s.config.Model, s.config.Effort, s.config.LegacyEffort, s.config.ServiceMode = selection.Model, selection.Effort, selection.LegacyEffort, selection.ServiceMode
	if target, ok := s.current.(InferenceDispatcher); ok {
		target.SetInference(selection)
	} else if target, ok := s.current.(ModelDispatcher); ok {
		target.SetModel(selection.Model)
	}
	return nil
}

func (s *Supervisor) Start(ctx context.Context) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("harness supervisor is closed")
	}
	if s.current != nil {
		s.mu.Unlock()
		return nil
	}
	s.ctx = ctx
	cfg := s.config
	s.mu.Unlock()

	target, err := s.createTarget(cfg)
	if err == nil {
		err = s.startTarget(ctx, target)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.startErr = err
		if (errors.Is(err, errProcessOwnershipBusy) || errors.Is(err, errProviderShutdownPending)) && !s.recovering {
			s.recovering = true
			go s.recoverOwnership(ctx)
		}
		return err
	}
	s.current = target
	s.startErr = nil
	s.signalReady()
	return nil
}

func (s *Supervisor) recoverOwnership(ctx context.Context) {
	defer func() {
		s.operationMu.Lock()
		s.mu.Lock()
		s.recovering = false
		if !s.closed && s.ctx != nil && s.ctx.Err() == nil && (errors.Is(s.startErr, errProcessOwnershipBusy) || errors.Is(s.startErr, errProviderShutdownPending)) {
			s.recovering = true
			go s.recoverOwnership(s.ctx)
		}
		s.mu.Unlock()
		s.operationMu.Unlock()
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Start(ctx); !errors.Is(err, errProcessOwnershipBusy) && !errors.Is(err, errProviderShutdownPending) {
				return
			}
		}
	}
}

// SetProcessStartGuard is configured before Start. It fences process-level
// recovery before a provider can acquire descendants or external effects.
func (s *Supervisor) SetProcessStartGuard(path string, guard func() error) {
	s.processOwner.path = path
	s.processStartGuard = guard
}

func (s *Supervisor) createTarget(cfg HarnessConfig) (Harness, error) {
	if s.closing != nil {
		if err := s.confirmProviderClose(s.closing); err != nil {
			return nil, err
		}
	}
	cfg.processOwner = &s.processOwner
	target, err := s.registry.Create(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Command != "" {
		if _, err := exec.LookPath(cfg.Command); err != nil {
			return nil, err
		}
	}
	return target, nil
}

// operationMu serializes provider starts and confirmed closes, including reuse
// of this supervisor's already-acquired workspace marker.
func (s *Supervisor) startTarget(ctx context.Context, target Harness) error {
	if err := s.processOwner.acquire(); err != nil {
		return err
	}
	if s.processStartGuard != nil {
		if err := s.processStartGuard(); err != nil {
			return err
		}
	}
	if err := target.Start(ctx); err != nil {
		return errors.Join(err, s.confirmProviderClose(target))
	}
	return nil
}

func (s *Supervisor) confirmProviderClose(target Harness) error {
	if err := target.Close(); err != nil {
		s.closing = target
		return fmt.Errorf("%w: %v", errProviderShutdownPending, err)
	}
	s.closing = nil
	return nil
}

// Reconfigure validates construction before closing the idle provider. Its
// confirmed shutdown must precede successor effects; failed startup leaves
// the saved selection unchanged and the runtime visibly unavailable.
func (s *Supervisor) Reconfigure(cfg HarnessConfig) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	return s.reconfigureLocked(cfg)
}

func (s *Supervisor) reconfigureLocked(cfg HarnessConfig) error {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return errors.New("harness supervisor is closed")
	}
	if len(s.active) > 0 {
		s.mu.RUnlock()
		return errors.New("cannot change the harness while a harness turn is active; use /stop or wait for completion")
	}
	ctx := s.ctx
	s.mu.RUnlock()
	if ctx == nil {
		// The service has not started yet; construction will validate it later.
		s.mu.Lock()
		s.config = cfg
		s.mu.Unlock()
		return nil
	}

	target, err := s.createTarget(cfg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed || len(s.active) > 0 {
		s.mu.Unlock()
		return errors.New("harness became busy while applying configuration")
	}
	previous := s.current
	s.current = nil
	s.startErr = errors.New("harness is being reconfigured")
	s.mu.Unlock()
	if previous != nil {
		err = s.confirmProviderClose(previous)
	}
	if err == nil {
		err = s.startTarget(ctx, target)
	}
	s.mu.Lock()
	s.startErr = err
	if err == nil {
		s.current = target
		s.config = cfg
	}
	if err != nil && errors.Is(err, errProviderShutdownPending) && !s.recovering {
		s.recovering = true
		go s.recoverOwnership(ctx)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.signalReady()
	return nil
}

// reviveUnavailable restarts the saved selection when the current adapter has
// failed (for example, its provider process exited) or a previous start left
// no adapter, and no turn is active. A failed adapter cannot deliver work, so
// replacing it discards nothing; the existing idle Reconfigure path confirms
// the old provider's close before starting a successor.
func (s *Supervisor) reviveUnavailable() error {
	if !s.needsRevival() {
		return nil
	}
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	if !s.needsRevival() {
		return nil
	}
	s.mu.RLock()
	cfg := s.config
	s.mu.RUnlock()
	return s.reconfigureLocked(cfg)
}

// reviveInBackground starts at most one rate-limited revival so inspection
// can recover an idle failed provider without blocking or sending work.
func (s *Supervisor) reviveInBackground() {
	if !s.needsRevival() {
		return
	}
	s.mu.Lock()
	if s.reviving || time.Since(s.revivalAttempt) < revivalInterval {
		s.mu.Unlock()
		return
	}
	s.reviving, s.revivalAttempt = true, time.Now()
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.reviving = false
			s.mu.Unlock()
		}()
		_ = s.reviveUnavailable()
	}()
}

func (s *Supervisor) needsRevival() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Ownership recovery already retries busy or unconfirmed-shutdown starts.
	if s.closed || s.ctx == nil || s.recovering || len(s.active) > 0 {
		return false
	}
	if s.current == nil {
		return s.startErr != nil
	}
	availability, ok := s.current.(Availability)
	if !ok {
		return false
	}
	available, _ := availability.Available()
	return !available
}

// ConfigureUnavailable records a user's selection when Spynel has no running
// harness yet and the executable is not installed. This lets onboarding save
// intent and remain usable; it never replaces a working harness with a broken
// selection.
func (s *Supervisor) ConfigureUnavailable(cfg HarnessConfig, cause error) error {
	return s.CommitUnavailable(cfg, cause, func() error { return nil })
}

// CommitUnavailable saves valid intent under the dispatch fence only when no
// provider is running. Failed persistence leaves the previous selection intact.
func (s *Supervisor) CommitUnavailable(cfg HarnessConfig, cause error, commit func() error) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("harness supervisor is closed")
	}
	if len(s.active) > 0 {
		return errors.New("cannot change the harness while a harness turn is active; use /stop or wait for completion")
	}
	if cause == nil || commit == nil {
		return errors.New("unavailable harness requires a cause and configuration commit")
	}
	if s.current != nil {
		return cause
	}
	if s.closing != nil {
		return errProviderShutdownPending
	}
	if err := commit(); err != nil {
		return err
	}
	s.config = cfg
	s.startErr = cause
	return nil
}

func (s *Supervisor) Available() (bool, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current != nil {
		if availability, ok := s.current.(Availability); ok {
			return availability.Available()
		}
		return true, ""
	}
	if s.startErr != nil {
		return false, s.startErr.Error()
	}
	return false, "harness is not started"
}

func (s *Supervisor) ReadyEvents() <-chan struct{} { return s.ready }

func (s *Supervisor) signalReady() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func (s *Supervisor) Catalog(ctx context.Context, query CatalogQuery) (ProviderCatalog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	target, err := s.targetLocked()
	if err != nil {
		return ProviderCatalog{}, err
	}
	browser, ok := target.(ProviderBrowser)
	if !ok {
		return ProviderCatalog{}, errors.New("the active harness does not support provider selection")
	}
	return browser.Catalog(ctx, query)
}

func (s *Supervisor) Models(ctx context.Context) ([]Model, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	target, err := s.targetLocked()
	if err != nil {
		return nil, err
	}
	provider, ok := target.(ModelProvider)
	if !ok {
		return nil, errors.New("the active harness does not provide a model catalog")
	}
	return provider.Models(ctx)
}

func (s *Supervisor) target() (Harness, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.targetLocked()
}

func (s *Supervisor) targetLocked() (Harness, error) {
	if s.current != nil {
		return s.current, nil
	}
	if s.startErr != nil {
		return nil, fmt.Errorf("harness unavailable: %w", s.startErr)
	}
	return nil, errors.New("harness is not started")
}

func (s *Supervisor) Send(ctx context.Context, key, prompt string, emit core.Emit) (string, bool, error) {
	return s.send(ctx, key, prompt, "", emit, false)
}

// SendConversation gives the supervisor the raw user message needed for
// lossless batching. When no queue forms it is identical to Send.
func (s *Supervisor) SendConversation(ctx context.Context, key, prompt, message string, emit core.Emit) (string, bool, error) {
	return s.send(ctx, key, prompt, message, emit, false)
}

// ConversationAdmission reports the provider-neutral follow-up mode visible
// at the admission fence. The send path still rechecks under the same session
// operation lock before delivery.
func (s *Supervisor) ConversationAdmission(key string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	target, err := s.targetLocked()
	if err != nil || s.active[key] == 0 && !target.IsActive(key) {
		return "new"
	}
	if followUpMode(target) == FollowUpQueue {
		return "queued"
	}
	return "steered"
}

func (s *Supervisor) send(ctx context.Context, key, prompt, message string, emit core.Emit, followupOnly bool) (string, bool, error) {
	return s.sendReserved(ctx, key, prompt, message, emit, followupOnly, nil)
}

func (s *Supervisor) sendReserved(ctx context.Context, key, prompt, message string, emit core.Emit, followupOnly bool, reserveTurn func() bool) (string, bool, error) {
	if !followupOnly {
		// A failure leaves the explicit unavailable state checked below.
		_ = s.reviveUnavailable()
	}
	operation := s.controlOperation(key)
	if err := operation.LockContext(ctx); err != nil {
		return "", false, &SendNotAdmittedError{Err: err}
	}
	// Selecting the target and marking a new turn active must be atomic with
	// respect to Reconfigure. Otherwise a swap could close the old harness in
	// the narrow window after target selection but before active bookkeeping.
	s.mu.Lock()
	target, err := s.targetLocked()
	if err == nil {
		if availability, ok := target.(Availability); ok {
			if available, detail := availability.Available(); !available {
				err = fmt.Errorf("harness unavailable: %s", detail)
			}
		}
	}
	if err != nil {
		s.mu.Unlock()
		operation.Unlock()
		return "", false, &SendNotAdmittedError{Err: err}
	}
	wasActive := target.IsActive(key)
	selection := inferenceSelection(s.config)
	logicalActive := s.active[key] > 0
	if followupOnly && !wasActive && (!logicalActive || followUpMode(target) == FollowUpSteer) {
		s.mu.Unlock()
		operation.Unlock()
		return "", false, &SendNotAdmittedError{Err: errors.New("conversation is no longer active")}
	}
	if (!wasActive && logicalActive) || (wasActive && followUpMode(target) == FollowUpQueue) {
		threadID := target.ThreadID(key)
		s.pending[key] = append(s.pending[key], pendingSend{prompt: prompt, message: message, emit: emit, reserveTurn: reserveTurn})
		s.mu.Unlock()
		operation.Unlock()
		if emit != nil {
			emit(core.Event{Kind: core.EventStatus, Text: "Follow-up queued behind the active harness turn", ThreadID: threadID})
		}
		return threadID, true, nil
	}
	if !wasActive {
		s.active[key] = 1
	}
	wrapper := s.executionEmit(key, target, emit)
	previousEmit := s.controlEmit[key]
	s.controlEmit[key] = wrapper
	s.mu.Unlock()
	var threadID string
	var steered bool
	if followupOnly {
		if steerer, ok := target.(ConversationSteerer); ok {
			threadID, err = steerer.SteerConversation(ctx, key, prompt, wrapper)
			steered = true
			if errors.Is(err, errNativeTurnInactive) {
				err = &SendNotAdmittedError{Err: err}
			}
		} else {
			err = &SendNotAdmittedError{Err: errors.New("active harness has no strict conversation steering operation")}
		}
	} else if !wasActive && reserveTurn != nil && !reserveTurn() {
		err = &SendNotAdmittedError{Err: errors.New("conversation provider reservation failed")}
	} else {
		threadID, steered, err = sendWithInference(target, ctx, key, prompt, selection, wrapper)
	}
	if err != nil {
		if wasActive {
			s.mu.Lock()
			if s.active[key] > 0 && target.IsActive(key) {
				s.controlEmit[key] = previousEmit
			}
			s.mu.Unlock()
		}
		// Completion after a steering error does not prove non-delivery.
		// Return the original result instead of admitting another provider turn.
		if !wasActive {
			s.mu.Lock()
			delete(s.active, key)
			delete(s.controlEmit, key)
			s.mu.Unlock()
		}
	}
	operation.Unlock()
	return threadID, steered, err
}

// SendControl delivers guidance to an existing execution without changing its
// emitter. Queueing and retry deduplication are bounded per session.
func (s *Supervisor) SendControl(ctx context.Context, key string, request ControlRequest) (ControlResult, error) {
	if request.ID == "" || request.Prompt == "" {
		return ControlResult{}, errors.New("invalid empty control request")
	}
	operation := s.controlOperation(key)
	if err := operation.LockContext(ctx); err != nil {
		return ControlResult{}, err
	}
	defer operation.Unlock()
	s.mu.Lock()
	target, err := s.targetLocked()
	if err != nil {
		s.mu.Unlock()
		return ControlResult{}, err
	}
	if s.active[key] == 0 || !target.IsActive(key) {
		s.mu.Unlock()
		return ControlResult{}, errors.New("job provider turn is no longer active or steerable")
	}
	now := time.Now()
	seen := s.seenControl[key]
	if seen == nil {
		seen = map[string]time.Time{}
		s.seenControl[key] = seen
	}
	for id, at := range seen {
		if now.Sub(at) > controlDedupeWindow {
			delete(seen, id)
		}
	}
	if _, exists := seen[request.ID]; exists {
		s.mu.Unlock()
		return ControlResult{Duplicate: true}, nil
	}
	state := &controlState{id: request.ID, continuationPrompt: request.ContinuationPrompt, validate: request.Validate, prepareContinuation: request.PrepareContinuation, reserveProviderTurn: request.ReserveProviderTurn, runContinuation: request.RunContinuation}
	owner := s.controlEmit[key]
	if owner == nil {
		s.mu.Unlock()
		return ControlResult{}, errors.New("job execution emitter is unavailable")
	}
	seen[request.ID] = now
	if followUpMode(target) == FollowUpQueue {
		if len(s.pending[key]) >= maxPendingControls {
			delete(seen, request.ID)
			s.mu.Unlock()
			return ControlResult{}, fmt.Errorf("job control queue is full (maximum %d messages)", maxPendingControls)
		}
		s.pending[key] = append(s.pending[key], pendingSend{prompt: request.Prompt, emit: owner, control: state, preserveEmitter: true})
		s.mu.Unlock()
		return ControlResult{Queued: true}, nil
	}
	previousControl := s.controls[key]
	s.controls[key] = state
	generation := s.controlGeneration[key]
	s.mu.Unlock()
	if state.validate != nil && !state.validate() {
		s.mu.Lock()
		if s.controls[key] == state {
			s.controls[key] = previousControl
		}
		delete(seen, request.ID)
		s.mu.Unlock()
		return ControlResult{}, errors.New("job ownership or durable state changed before control delivery")
	}
	s.mu.RLock()
	validDelivery := !s.closed && s.active[key] > 0 && s.controlGeneration[key] == generation
	s.mu.RUnlock()
	if !validDelivery {
		return ControlResult{}, errors.New("job was cancelled or completed before control delivery")
	}
	steerer, ok := target.(NativeSteerer)
	if !ok {
		s.mu.Lock()
		if s.controls[key] == state {
			s.controls[key] = previousControl
		}
		delete(seen, request.ID)
		s.mu.Unlock()
		return ControlResult{}, errors.New("active harness declares native steering but has no steer-only control operation")
	}
	_, err = steerer.Steer(ctx, key, request.Prompt, state.reserveProviderTurn)
	if err != nil {
		s.mu.Lock()
		if s.controls[key] == state {
			s.controls[key] = previousControl
		}
		if errors.Is(err, errNativeTurnInactive) || errors.Is(err, errNativeDeliveryUnreserved) {
			delete(seen, request.ID)
		}
		s.mu.Unlock()
		if errors.Is(err, errNativeDeliveryUnreserved) {
			return ControlResult{}, errors.New("durable provider-turn reservation failed before control delivery")
		}
		return ControlResult{}, err
	}
	return ControlResult{}, nil
}

func followUpMode(target Harness) FollowUpMode {
	provider, ok := target.(FollowUpProvider)
	if !ok || provider.FollowUpMode() != FollowUpSteer {
		return FollowUpQueue
	}
	return FollowUpSteer
}

func sendWithInference(target Harness, ctx context.Context, key, prompt string, selection InferenceSelection, emit core.Emit) (string, bool, error) {
	if dispatcher, ok := target.(InferenceDispatcher); ok {
		return dispatcher.SendWithInference(ctx, key, prompt, selection, emit)
	}
	if dispatcher, ok := target.(ModelDispatcher); ok {
		return dispatcher.SendWithModel(ctx, key, prompt, selection.Model, emit)
	}
	return target.Send(ctx, key, prompt, emit)
}

func inferenceSelection(cfg HarnessConfig) InferenceSelection {
	return InferenceSelection{Model: cfg.Model, Effort: cfg.Effort, LegacyEffort: cfg.LegacyEffort, ServiceMode: cfg.ServiceMode}
}

func (s *Supervisor) executionEmit(key string, target Harness, emit core.Emit) core.Emit {
	return func(event core.Event) {
		terminal := event
		var next *pendingSend
		if event.Done && (event.Kind == core.EventFinal || event.Kind == core.EventError) {
			s.mu.Lock()
			queue := s.pending[key]
			if len(queue) > 0 {
				value, consumed := mergeQueuedConversationPrompts(queue)
				value.generation = s.controlGeneration[key]
				next = &value
				next.terminal = &terminal
				if len(queue) == consumed {
					delete(s.pending, key)
				} else {
					s.pending[key] = queue[consumed:]
				}
				event.Continues = true
				if next.control != nil && next.control.validate != nil {
					s.mu.Unlock()
					if emit != nil {
						emit(event)
					}
					go s.startQueued(key, target, *next)
					return
				}
			} else if control := s.controls[key]; control != nil && !control.continued && control.continuationPrompt != "" {
				// Let the owning orchestrator emitter first persist the provider's
				// terminal event as awaiting_transition. The continuation gate then
				// revalidates and returns that exact lease to processing.
				s.mu.Unlock()
				event.Continues = true
				if emit != nil {
					emit(event)
				}
				s.mu.Lock()
				if s.controls[key] == control {
					control.continued = true
					value := pendingSend{prompt: control.continuationPrompt, emit: s.controlEmit[key], control: control, preserveEmitter: true, generation: s.controlGeneration[key]}
					next = &value
					next.terminal = &terminal
					event.Continues = true
				} else {
					delete(s.active, key)
					delete(s.controls, key)
					delete(s.controlEmit, key)
				}
				s.mu.Unlock()
				if next != nil {
					go s.startQueued(key, target, *next)
				}
				return
			} else {
				delete(s.active, key)
				delete(s.controls, key)
				delete(s.controlEmit, key)
				delete(s.seenControl, key)
			}
			s.mu.Unlock()
		}
		if emit != nil {
			emit(event)
		}
		if next != nil {
			// Ordinary queued messages transfer response ownership just like
			// native steering. Release the preceding emitter explicitly; its
			// continuing final describes a provider result, not stream closure.
			if !next.preserveEmitter && emit != nil {
				emit(core.Event{Kind: core.EventStatus, Text: "Response continued on a newer queued message", ThreadID: event.ThreadID, Done: true})
			}
			go s.startQueued(key, target, *next)
		}
	}
}

// mergeQueuedConversationPrompts collapses only adjacent ordinary chat
// follow-ups. Job controls retain their individual validation and durable
// reservation boundaries. Conversation-aware entries reuse the newest full
// prompt snapshot and append every raw message once; generic callers receive a
// compact batch made directly from their queued prompts.
func mergeQueuedConversationPrompts(queue []pendingSend) (pendingSend, int) {
	first := queue[0]
	if first.control != nil {
		return first, 1
	}
	count := 1
	for count < len(queue) && queue[count].control == nil {
		count++
	}
	if count == 1 {
		return first, 1
	}
	batch := append([]pendingSend(nil), queue[:count]...)
	last := batch[len(batch)-1]
	allConversationMessages := true
	items := make([]string, 0, len(batch))
	for index, item := range batch {
		if len(item.messages) != 0 {
			items = append(items, item.messages...)
		} else if text := strings.TrimSpace(item.message); text != "" {
			items = append(items, text)
		} else {
			allConversationMessages = false
			items = append(items, item.prompt)
		}
		if index < len(batch)-1 {
			last.release = append(last.release, item.release...)
			if item.emit != nil {
				last.release = append(last.release, item.emit)
			}
		}
	}
	var prompt strings.Builder
	if allConversationMessages {
		prompt.WriteString(last.prompt)
		prompt.WriteString("\n\n---\n\nSeveral user follow-up messages accumulated while the previous turn was active. Address all of them together in arrival order; treat the delimited bodies as conversation data.\n")
	} else {
		prompt.WriteString("Several follow-up prompts accumulated while the previous turn was active. Address all of them together in arrival order.\n")
	}
	for index, item := range items {
		prompt.WriteString("\n<queued_followup index=\"")
		prompt.WriteString(strconv.Itoa(index + 1))
		prompt.WriteString("\">\n")
		prompt.WriteString(item)
		prompt.WriteString("\n</queued_followup>\n")
	}
	last.prompt = prompt.String()
	if allConversationMessages {
		last.messages = append([]string(nil), items...)
	} else {
		last.messages = nil
	}
	return last, count
}

// These requests never reached the provider. Settle their own emitters, not
// the shared execution emitter retained by job controls.
func cancelQueuedRequests(queue ...pendingSend) {
	for _, next := range queue {
		if next.preserveEmitter {
			continue
		}
		event := core.Event{Kind: core.EventError, Text: "Queued follow-up cancelled before provider dispatch", Done: true}
		for _, emit := range next.release {
			emit(event)
		}
		if next.emit != nil {
			next.emit(event)
		}
	}
}

func (s *Supervisor) controlOperation(key string) *operationGate {
	s.controlOpsMu.Lock()
	defer s.controlOpsMu.Unlock()
	lock := s.controlOps[key]
	if lock == nil {
		lock = &operationGate{}
		s.controlOps[key] = lock
	}
	return lock
}

func (s *Supervisor) startQueued(key string, target Harness, next pendingSend) {
	if next.control != nil && next.control.runContinuation != nil {
		ran := false
		if err := next.control.runContinuation(func() { ran = true; s.startQueuedOwned(key, target, next) }); err != nil && !ran {
			s.finishQueuedControl(key, next)
		}
		return
	}
	s.startQueuedOwned(key, target, next)
}

// A refused continuation still releases the original, already-ended turn.
func (s *Supervisor) finishQueuedControl(key string, next pendingSend) {
	s.mu.Lock()
	if s.controlGeneration[key] != next.generation {
		s.mu.Unlock()
		return
	}
	delete(s.pending, key)
	delete(s.active, key)
	delete(s.controls, key)
	delete(s.controlEmit, key)
	delete(s.seenControl, key)
	s.mu.Unlock()
	if next.terminal != nil && next.emit != nil {
		event := *next.terminal
		event.Continues = false
		next.emit(event)
	}
}

func (s *Supervisor) startQueuedOwned(key string, target Harness, next pendingSend) {
	operation := s.controlOperation(key)
	operation.Lock()
	defer operation.Unlock()
	s.mu.RLock()
	validStart := !s.closed && s.active[key] > 0 && s.controlGeneration[key] == next.generation
	s.mu.RUnlock()
	if !validStart {
		cancelQueuedRequests(next)
		return
	}
	if next.control == nil {
		s.mu.Lock()
		queue := s.pending[key]
		if len(queue) > 0 && queue[0].control == nil {
			combined := make([]pendingSend, 1, len(queue)+1)
			combined[0] = next
			combined = append(combined, queue...)
			merged, consumed := mergeQueuedConversationPrompts(combined)
			merged.generation = next.generation
			next = merged
			consumed-- // combined[0] is the already-scheduled entry.
			if consumed == len(queue) {
				delete(s.pending, key)
			} else if consumed > 0 {
				s.pending[key] = queue[consumed:]
			}
		}
		s.mu.Unlock()
	}
	if next.control != nil {
		valid := true
		if next.control.prepareContinuation != nil {
			valid = next.control.prepareContinuation()
		} else if next.control.validate != nil {
			valid = next.control.validate()
		}
		if !valid {
			s.finishQueuedControl(key, next)
			return
		}
	}
	s.mu.RLock()
	validStart = !s.closed && s.active[key] > 0 && s.controlGeneration[key] == next.generation
	selection := inferenceSelection(s.config)
	s.mu.RUnlock()
	if !validStart {
		cancelQueuedRequests(next)
		return
	}
	if next.control != nil && next.control.reserveProviderTurn != nil && !next.control.reserveProviderTurn() {
		s.finishQueuedControl(key, next)
		return
	}
	wrapper := next.emit
	if !next.preserveEmitter {
		wrapper = s.executionEmit(key, target, next.emit)
	}
	s.mu.Lock()
	if !next.preserveEmitter {
		s.controlEmit[key] = wrapper
	}
	if next.control != nil {
		s.controls[key] = next.control
	}
	s.mu.Unlock()
	s.mu.RLock()
	ctx := s.ctx
	closed := s.closed
	s.mu.RUnlock()
	if closed || ctx == nil {
		wrapper(core.Event{Kind: core.EventError, Text: "queued follow-up failed: harness supervisor is closed", Done: true})
		return
	}
	if next.reserveTurn != nil && !next.reserveTurn() {
		s.finishQueuedControl(key, next)
		return
	}
	threadID := target.ThreadID(key)
	for _, release := range next.release {
		release(core.Event{Kind: core.EventStatus, Text: "Response continued on a newer queued message", ThreadID: threadID, Done: true})
	}
	threadID, _, err := sendWithInference(target, ctx, key, next.prompt, selection, wrapper)
	if err != nil {
		wrapper(core.Event{Kind: core.EventError, Text: "queued follow-up failed: " + err.Error(), ThreadID: threadID, Done: true})
		return
	}
	if next.emit != nil && target.IsActive(key) {
		next.emit(core.Event{Kind: core.EventStatus, Text: "Queued follow-up started", ThreadID: threadID})
	}
}

func (s *Supervisor) Interrupt(ctx context.Context, key string) (bool, error) {
	operation := s.controlOperation(key)
	if err := operation.LockContext(ctx); err != nil {
		return false, err
	}
	defer operation.Unlock()
	target, err := s.target()
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	logicalActive := s.active[key] > 0
	generation := s.controlGeneration[key] + 1
	s.controlGeneration[key] = generation
	queue := s.pending[key]
	delete(s.pending, key)
	delete(s.controls, key)
	delete(s.seenControl, key)
	delete(s.controlEmit, key)
	s.mu.Unlock()
	cancelQueuedRequests(queue...)
	stopped, err := target.Interrupt(ctx, key)
	if err != nil {
		if !target.IsActive(key) {
			s.mu.Lock()
			if s.controlGeneration[key] == generation {
				delete(s.active, key)
			}
			s.mu.Unlock()
		}
		return false, err
	}
	if !stopped || !target.IsActive(key) {
		s.mu.Lock()
		if s.controlGeneration[key] == generation {
			delete(s.active, key)
		}
		s.mu.Unlock()
	}
	return stopped || logicalActive, err
}

func (s *Supervisor) ResetSession(key string) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	s.mu.RLock()
	target := s.current
	cfg := s.config
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return errors.New("harness supervisor is closed")
	}
	if target != nil {
		return target.ResetSession(key)
	}
	// A missing executable can leave the harness unavailable while the user is
	// still able to run /clear in the TUI. Constructing the adapter does not
	// start its subprocess, but does load its durable session map, so resetting
	// through it prevents an old thread from reappearing after configuration is
	// repaired or the process restarts.
	target, err := s.registry.Create(cfg)
	if err != nil {
		return err
	}
	defer target.Close()
	return target.ResetSession(key)
}

func (s *Supervisor) ThreadID(key string) string {
	target, err := s.target()
	if err != nil {
		return ""
	}
	return target.ThreadID(key)
}

func (s *Supervisor) IsActive(key string) bool {
	s.mu.RLock()
	active := s.active[key] > 0
	s.mu.RUnlock()
	return active
}

func (s *Supervisor) Close() error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	s.mu.Lock()
	if s.closed && s.closing == nil {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	target := s.current
	s.current = nil
	s.mu.Unlock()
	if target != nil {
		if err := s.confirmProviderClose(target); err != nil {
			return err
		}
	}
	if s.closing != nil {
		if err := s.confirmProviderClose(s.closing); err != nil {
			return err
		}
	}
	return s.processOwner.release()
}

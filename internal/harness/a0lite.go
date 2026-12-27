package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agent0ai/spynel/internal/core"
	"github.com/agent0ai/spynel/internal/fsx"
)

// A0 Lite owns chat history. Each top-level turn opens one isolated process;
// follow-ups use that process's ordinary slash commands, not another turn.
type A0Lite struct {
	cfg       HarnessConfig
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	processes sync.WaitGroup
	selection InferenceSelection
	sessions  map[string]liteSession
	active    map[string]*liteTurn
}

type liteSession struct {
	ID     string `json:"id"`
	Policy string `json:"policy"`
}

type liteTurn struct {
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	input     io.WriteCloser
	scanner   *bufio.Scanner
	emit      core.Emit
	mu        sync.Mutex
	pending   *liteCommand
	accepting bool
}

type liteCommand struct {
	replace bool
	emit    core.Emit
	ack     chan error
}

type liteEvent struct {
	Session, Delta, Tool, Error, Output string
	Assistant                           *string
	Code                                *int
	Done                                bool
}

const liteLimit = 16 << 20

var liteID = regexp.MustCompile(`^[a-zA-Z0-9]+$`)

func NewA0Lite(cfg HarnessConfig) (*A0Lite, error) {
	if cfg.Sandbox != "" && cfg.Sandbox != "danger-full-access" {
		return nil, errors.New("A0 Lite requires danger-full-access; --isolated isolates settings, not shell access")
	}
	if cfg.Command == "" {
		cfg.Command = "a0lite"
	}
	a := &A0Lite{cfg: cfg, selection: inferenceSelection(cfg), sessions: map[string]liteSession{}, active: map[string]*liteTurn{}}
	if cfg.SessionsFile != "" {
		data, err := os.ReadFile(cfg.SessionsFile)
		if err == nil {
			err = json.Unmarshal(data, &a.sessions)
		}
		if a.sessions == nil {
			return nil, errors.New("invalid A0 Lite session map")
		}
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, s := range a.sessions {
			if !liteID.MatchString(s.ID) {
				return nil, errors.New("invalid A0 Lite session id")
			}
		}
	}
	return a, nil
}

func (a *A0Lite) Start(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx == nil {
		a.ctx, a.cancel = context.WithCancel(ctx)
	}
	return a.ctx.Err()
}

func (a *A0Lite) Close() error {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	return waitProviderProcesses(&a.processes)
}

func (*A0Lite) FollowUpMode() FollowUpMode { return FollowUpSteer }

func (a *A0Lite) ThreadID(key string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[key].ID
}

func (a *A0Lite) IsActive(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active[key] != nil
}

func (a *A0Lite) ResetSession(key string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[key] != nil {
		return errors.New("cannot reset an active A0 Lite session")
	}
	return a.remember(key, liteSession{})
}

func (a *A0Lite) remember(key string, s liteSession) error {
	if a.sessions[key] == s {
		return nil
	}
	sessions := maps.Clone(a.sessions)
	if s.ID == "" {
		delete(sessions, key)
	} else {
		sessions[key] = s
	}
	if file := a.cfg.SessionsFile; file != "" {
		data, err := json.MarshalIndent(sessions, "", "  ")
		if err != nil {
			return err
		}
		if err = fsx.AtomicWriteFile(file, append(data, '\n'), 0600); err != nil {
			return err
		}
	}
	a.sessions = sessions
	return nil
}

func (a *A0Lite) Catalog(ctx context.Context, query CatalogQuery) (ProviderCatalog, error) {
	if query.Model != nil {
		// A0 Lite accepts manual effort; its model list has no effort metadata.
		label := *query.Model
		if label == "" {
			label = "Harness default"
		}
		return ProviderCatalog{Models: []Model{{ID: *query.Model, DisplayName: label}}}, nil
	}
	name := query.Provider
	args := []string{"--session=", "pipe", "catalog"}
	if name != "" {
		args = append(args, name)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.cfg.Command, args...)
	output := newTailBuffer(liteLimit + 1)
	cmd.Dir, cmd.Stdout, cmd.WaitDelay = a.cfg.Cwd, output, 2*time.Second
	if err := startProvider(cmd, a.cfg.processOwner); err != nil {
		return ProviderCatalog{}, err
	}
	if err := cmd.Wait(); err != nil {
		return ProviderCatalog{}, errors.New("cannot load A0 Lite catalog; check provider setup and Pipe catalog support")
	}
	var result struct {
		Provider, Model string
		Providers       map[string]string
		Models          []string
	}
	data := output.String()
	if len(data) > liteLimit || json.Unmarshal([]byte(data), &result) != nil || (name == "" && result.Providers == nil) || (name != "" && result.Models == nil) {
		return ProviderCatalog{}, errors.New("invalid A0 Lite catalog")
	}
	catalog := ProviderCatalog{Provider: result.Provider, Providers: result.Providers}
	for _, id := range result.Models {
		if id != "" {
			catalog.Models = append(catalog.Models, Model{ID: name + "/" + id, DisplayName: id, Default: id == result.Model})
		}
	}
	return catalog, nil
}

func (a *A0Lite) SetInference(s InferenceSelection) {
	a.mu.Lock()
	a.selection = s
	a.mu.Unlock()
}

func (a *A0Lite) Send(ctx context.Context, key, prompt string, emit core.Emit) (string, bool, error) {
	a.mu.Lock()
	s := a.selection
	a.mu.Unlock()
	return a.SendWithInference(ctx, key, prompt, s, emit)
}

func (a *A0Lite) SendWithInference(ctx context.Context, key, prompt string, s InferenceSelection, emit core.Emit) (string, bool, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", false, &SendNotAdmittedError{Err: errors.New("empty A0 Lite prompt")}
	}
	a.mu.Lock()
	if a.active[key] != nil {
		a.mu.Unlock()
		id, err := a.SteerConversation(ctx, key, prompt, emit)
		return id, true, err
	}
	if a.ctx == nil || a.ctx.Err() != nil {
		a.mu.Unlock()
		return "", false, &SendNotAdmittedError{Err: errors.New("A0 Lite is not running")}
	}
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return "", false, &SendNotAdmittedError{Err: err}
	}
	if err := ValidateInferenceSelection(nil, s); err != nil {
		a.mu.Unlock()
		return "", false, &SendNotAdmittedError{Err: err}
	}
	// Isolated overrides persist in the chat. Never inherit a previous selection after a reset.
	policy := strings.Join([]string{a.cfg.Command, a.cfg.Cwd, s.Model, s.Effort}, "\x1f")
	id := ""
	if saved := a.sessions[key]; saved.Policy == policy {
		id = saved.ID
	}
	life, cancel := context.WithCancel(a.ctx)
	turn := &liteTurn{cancel: cancel, emit: emit}
	a.active[key] = turn
	a.processes.Add(1)
	a.mu.Unlock()

	args := []string{"--isolated"}
	if s.Model != "" {
		settings := map[string]string{"model": s.Model}
		if provider, model, ok := strings.Cut(s.Model, "/"); ok {
			settings["provider"], settings["model"] = provider, model
		}
		config, _ := json.Marshal(settings)
		args = append(args, "--config="+string(config))
	}
	if id != "" {
		args = append(args, "/resume", id)
	}
	turn.cmd = exec.CommandContext(life, a.cfg.Command, append(args, "/pipe")...)
	turn.cmd.Dir = a.cfg.Cwd
	diagnostic := newTailBuffer(8192)
	turn.cmd.Stderr = diagnostic
	if a.cfg.Stderr != nil {
		turn.cmd.Stderr = io.MultiWriter(diagnostic, a.cfg.Stderr)
	}
	turn.cmd.WaitDelay = 2 * time.Second
	startup, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	abort := context.AfterFunc(startup, cancel)
	opened, err := turn.open(a.cfg.processOwner, id, s.Effort)
	if err == nil {
		a.mu.Lock()
		err = a.remember(key, liteSession{opened, policy})
		a.mu.Unlock()
	}
	if err == nil {
		err = startup.Err()
	}
	if err == nil {
		err = turn.write("message", prompt, nil)
	} else {
		err = &SendNotAdmittedError{Err: err}
	}
	if err == nil {
		err = turn.reply()
	}
	abort()
	if err != nil {
		cancel()
		if turn.cmd.Process != nil {
			_ = turn.cmd.Wait()
		}
		if detail := strings.TrimSpace(providerDiagnostic(diagnostic.String())); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		a.remove(key)
		a.processes.Done()
		return id, false, fmt.Errorf("start A0 Lite turn: %w", err)
	}
	turn.mu.Lock()
	turn.accepting = true
	turn.mu.Unlock()
	go a.run(key, opened, turn)
	return opened, false, nil
}

func (a *A0Lite) remove(key string) {
	a.mu.Lock()
	delete(a.active, key)
	a.mu.Unlock()
}

func (t *liteTurn) open(owner *processOwnership, id, effort string) (string, error) {
	var err error
	t.input, err = providerStdin(t.cmd)
	if err != nil {
		return "", err
	}
	out, err := t.cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = startProvider(t.cmd, owner); err != nil {
		return "", err
	}
	t.scanner = bufio.NewScanner(out)
	t.scanner.Buffer(make([]byte, 64*1024), liteLimit)
	event, err := t.read()
	if err != nil {
		return "", err
	}
	if !liteID.MatchString(event.Session) || id != "" && event.Session != id {
		return "", errors.New("invalid A0 Lite session handshake")
	}
	if effort != "" {
		if err = t.write("command", "/reasoning "+effort, nil); err != nil {
			return "", err
		}
		if err = t.reply(); err != nil {
			return "", err
		}
	}
	return event.Session, nil
}

func (t *liteTurn) write(field, text string, reserve func() bool) error {
	data, err := json.Marshal(map[string]string{field: text})
	if err != nil {
		return err
	}
	if len(data) >= liteLimit {
		return &SendNotAdmittedError{Err: errors.New("A0 Lite message exceeds 16 MiB")}
	}
	if reserve != nil && !reserve() {
		return errNativeDeliveryUnreserved
	}
	_, err = t.input.Write(append(data, '\n'))
	return err
}

func (t *liteTurn) read() (liteEvent, error) {
	var event liteEvent
	if !t.scanner.Scan() {
		if err := t.scanner.Err(); err != nil {
			return event, err
		}
		return event, errors.New("A0 Lite pipe closed unexpectedly")
	}
	if json.Unmarshal(t.scanner.Bytes(), &event) != nil {
		return event, errors.New("invalid A0 Lite pipe event")
	}
	if event.Error != "" {
		return event, errors.New(providerDiagnostic(event.Error))
	}
	return event, nil
}

func (t *liteTurn) reply() error {
	event, err := t.read()
	if err != nil {
		return err
	}
	return event.commandError()
}

func (e liteEvent) commandError() error {
	if e.Code == nil {
		return errors.New("missing A0 Lite acknowledgement")
	}
	if *e.Code != 0 {
		return fmt.Errorf("A0 Lite command failed: %s", providerDiagnostic(e.Output))
	}
	return nil
}

func (a *A0Lite) Steer(ctx context.Context, key, prompt string, reserve func() bool) (string, error) {
	return a.control(ctx, key, "/message "+prompt, nil, false, reserve)
}

func (a *A0Lite) SteerConversation(ctx context.Context, key, prompt string, emit core.Emit) (string, error) {
	return a.control(ctx, key, "/message "+prompt, emit, true, nil)
}

func (a *A0Lite) Interrupt(ctx context.Context, key string) (bool, error) {
	_, err := a.control(ctx, key, "/stop", nil, false, nil)
	if errors.Is(err, errNativeTurnInactive) {
		return false, nil
	}
	return err == nil, err
}

// The reader changes stream ownership at the acknowledgement, never on a write.
func (a *A0Lite) control(ctx context.Context, key, line string, emit core.Emit, replace bool, reserve func() bool) (string, error) {
	if strings.TrimSpace(line) == "/message" {
		return "", &SendNotAdmittedError{Err: errors.New("empty A0 Lite message")}
	}
	a.mu.Lock()
	t, id := a.active[key], a.sessions[key].ID
	a.mu.Unlock()
	if t == nil {
		return id, errNativeTurnInactive
	}
	t.mu.Lock()
	if !t.accepting || t.pending != nil {
		t.mu.Unlock()
		return id, errNativeTurnInactive
	}
	if err := ctx.Err(); err != nil {
		t.mu.Unlock()
		return id, &SendNotAdmittedError{Err: err}
	}
	request := &liteCommand{replace, emit, make(chan error, 1)}
	err := t.write("command", line, reserve)
	if err == nil {
		t.pending = request
	}
	t.mu.Unlock()
	if err != nil {
		return id, err
	}
	ctx, cancel := context.WithTimeout(ctx, providerWriteTimeout)
	defer cancel()
	select {
	case err := <-request.ack:
		return id, err
	case <-ctx.Done():
		// A lost acknowledgement neither cancels the original turn nor transfers its emitter.
		t.mu.Lock()
		if t.pending == request {
			request.replace = false
			t.mu.Unlock()
			return id, ctx.Err()
		}
		t.mu.Unlock()
		return id, <-request.ack
	}
}

func (a *A0Lite) run(key, id string, t *liteTurn) {
	defer a.processes.Done()
	var text strings.Builder
	last := ""
	send := func(e core.Event) {
		if t.emit != nil {
			e.ThreadID = id
			t.emit(e)
		}
	}
	send(core.Event{Kind: core.EventStatus, Text: "A0 Lite turn started", Execution: &core.ExecutionStatus{State: "running"}})
	var err error
	for {
		var e liteEvent
		e, err = t.read()
		if err != nil || e.Done {
			break
		}
		switch {
		case e.Code != nil:
			t.mu.Lock()
			p := t.pending
			if p == nil {
				t.mu.Unlock()
				err = errors.New("unexpected A0 Lite acknowledgement")
				break
			}
			failure := e.commandError()
			t.pending = nil
			p.ack <- failure // settle before calling an emitter that may block
			t.mu.Unlock()
			if failure == nil && p.replace {
				send(core.Event{Kind: core.EventStatus, Text: "Response continued on a newer message", Done: true})
				t.emit = p.emit
			}
		case e.Delta != "":
			send(core.Event{Kind: core.EventDelta, Text: e.Delta})
		case e.Assistant != nil:
			if text.Len() > 0 {
				text.WriteString("\n\n")
			}
			last = *e.Assistant
			text.WriteString(last)
		case e.Tool != "":
			send(core.Event{Kind: core.EventStatus, Text: "A0 Lite tool: " + e.Tool, Execution: &core.ExecutionStatus{State: "running", Detail: e.Tool}})
		default:
			err = errors.New("unknown A0 Lite event")
		}
		if err != nil {
			break
		}
	}
	t.mu.Lock()
	t.accepting = false
	if t.pending != nil {
		t.pending.ack <- errors.New("A0 Lite ended before acknowledging the command")
		t.pending = nil
	}
	t.mu.Unlock()
	_ = t.input.Close()
	// Give the CLI time to release the chat socket and terminal children on stop as well.
	kill := time.AfterFunc(providerWriteTimeout, t.cancel)
	if wait := t.cmd.Wait(); err == nil {
		err = wait
	}
	kill.Stop()
	t.cancel()
	a.remove(key)
	if err != nil {
		send(core.Event{Kind: core.EventError, Text: err.Error(), Done: true})
		return
	}
	send(core.Event{Kind: core.EventFinal, Text: text.String(), FinalText: &last, Done: true})
}

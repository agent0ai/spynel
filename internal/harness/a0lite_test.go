package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent0ai/spynel/internal/core"
)

func runLiteFixture() int {
	if slices.Contains(os.Args, "--check") {
		fmt.Println("a0lite pipe 1")
		return 0
	}
	if slices.Contains(os.Args, "catalog") {
		switch os.Args[len(os.Args)-1] {
		case "catalog":
			fmt.Println(`{"provider":"test","model":"org/model","providers":{"test":"Test API"}}`)
		case "test":
			fmt.Println(`{"model":"org/model","models":["org/model"]}`)
		default:
			return 1
		}
		return 0
	}
	fmt.Println(`{"session":"chat1"}`)
	in := json.NewDecoder(os.Stdin)
	for {
		var req map[string]string
		if in.Decode(&req) != nil {
			return 1
		}
		command := req["command"]
		appendFixtureLog(map[string]string{"kind": "input", "text": command + req["message"]})
		fmt.Println(`{"code":0}`)
		switch {
		case command == "/stop":
			fmt.Println(`{"error":"Interrupted"}`)
			return 0
		case command == "/message finish":
			fmt.Println(`{"delta":"answer"}`)
			fmt.Println(`{"assistant":"answer"}`)
			fmt.Println(`{"done":true}`)
			return 0
		case req["message"] != "":
			fmt.Println(`{"delta":"working"}`)
			fmt.Println(`{"assistant":"working"}`)
			fmt.Println(`{"tool":"test"}`)
		}
	}
}

func TestA0LiteCatalog(t *testing.T) {
	command, root, _ := portableHarnessFixture(t, "a0lite")
	a, err := NewA0Lite(HarnessConfig{Command: command, Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defer a.Close()
	providers, err := a.Catalog(ctx, CatalogQuery{})
	if err != nil || providers.Provider != "test" || providers.Providers["test"] != "Test API" {
		t.Fatalf("providers: %#v, %v", providers, err)
	}
	catalog, err := a.Catalog(ctx, CatalogQuery{Provider: "test"})
	if err != nil || len(catalog.Models) != 1 || !catalog.Models[0].Default || catalog.Models[0].ID != "test/org/model" {
		t.Fatalf("models: %#v, %v", catalog, err)
	}
	if _, err := a.Catalog(ctx, CatalogQuery{Provider: "missing"}); err == nil || len(a.sessions) != 0 {
		t.Fatalf("unknown provider: %v, sessions: %d", err, len(a.sessions))
	}
}

func TestA0LiteNativeCommands(t *testing.T) {
	command, root, log := portableHarnessFixture(t, "a0lite")
	cfg := HarnessConfig{Name: "a0lite", Command: command, Cwd: root, Model: "test/org/model", Effort: "high", Sandbox: "danger-full-access", SessionsFile: filepath.Join(root, "sessions.json")}
	if _, err := ResolveCommand(cfg.Name, func(string) (string, error) { return command, nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	open := func() *A0Lite {
		target, err := NewBuiltinRegistry().Create(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = target.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := target.Close(); err != nil {
				t.Error(err)
			}
		})
		return target.(*A0Lite)
	}
	events := make(chan core.Event, 12)
	emit := func(e core.Event) { events <- e }
	next := func(kind string) core.Event {
		t.Helper()
		select {
		case e := <-events:
			if e.Kind != kind {
				t.Fatalf("want %s, got %+v", kind, e)
			}
			return e
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return core.Event{}
		}
	}
	a := open()
	prompt := "/literal\n$HOME 'quoted'"
	if id, steered, err := a.Send(ctx, "chat", prompt, emit); err != nil || id != "chat1" || steered {
		t.Fatal(id, steered, err)
	}
	next(core.EventStatus)
	next(core.EventDelta)
	next(core.EventStatus)
	reserved := 0
	if _, err := a.Steer(ctx, "chat", "denied", func() bool { return false }); !errors.Is(err, errNativeDeliveryUnreserved) {
		t.Fatal(err)
	}
	if _, err := a.Steer(ctx, "chat", "guide", func() bool { reserved++; return true }); err != nil || reserved != 1 {
		t.Fatal(err, reserved)
	}
	if _, err := a.SteerConversation(ctx, "chat", "finish", func(e core.Event) { e.RequestID = "new"; emit(e) }); err != nil {
		t.Fatal(err)
	}
	if e := next(core.EventStatus); !e.Done || e.RequestID != "" {
		t.Fatal(e)
	}
	if e := next(core.EventDelta); e.RequestID != "new" {
		t.Fatal(e)
	}
	if e := next(core.EventFinal); !e.Done || e.Text != "working\n\nanswer" || e.FinalText == nil || *e.FinalText != "answer" || e.RequestID != "new" {
		t.Fatal(e)
	}
	if _, err := a.SteerConversation(ctx, "chat", "late", emit); !errors.Is(err, errNativeTurnInactive) {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a = open()
	if _, _, err := a.Send(ctx, "chat", "again", emit); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.Interrupt(ctx, "chat"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	next(core.EventStatus)
	next(core.EventDelta)
	next(core.EventStatus)
	if e := next(core.EventError); !e.Done || e.Text != "Interrupted" {
		t.Fatal(e)
	}
	if err := a.ResetSession("chat"); err != nil || a.ThreadID("chat") != "" {
		t.Fatal(err)
	}
	var inputs, starts []string
	for _, r := range readFixtureRecords(t, log) {
		if r.Kind == "input" {
			inputs = append(inputs, r.Text)
		} else if slices.Contains(r.Args, "/pipe") {
			starts = append(starts, strings.Join(r.Args, " "))
		}
	}
	if !slices.Equal(inputs, []string{"/reasoning high", prompt, "/message guide", "/message finish", "/reasoning high", "again", "/stop"}) {
		t.Fatal(inputs)
	}
	const flags = `--isolated --config={"model":"org/model","provider":"test"}`
	if !slices.Equal(starts, []string{flags + " /pipe", flags + " /resume chat1 /pipe"}) {
		t.Fatal(starts)
	}
}

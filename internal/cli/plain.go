package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agent0ai/spynel/internal/app"
	"github.com/agent0ai/spynel/internal/config"
	"github.com/agent0ai/spynel/internal/core"
	"github.com/agent0ai/spynel/internal/harness"
	"github.com/agent0ai/spynel/internal/history"
	"github.com/agent0ai/spynel/internal/instance"
	"github.com/agent0ai/spynel/internal/localapi"
)

const (
	// Keep even worst-case JSON escaping below history's four-MiB per-record
	// reader bound. Larger inputs belong in repeatable --attach files.
	maxCLIInputBytes         = 512 * 1024
	maxCLIConversationTail   = 1000
	maxCLIConversationRunes  = 2 * 1024 * 1024
	defaultConversationLimit = 100
)

type messageRunOptions struct {
	RequestID    string
	Socket       string
	JSON         bool
	Stream       bool
	FollowupOnly bool
	Attachments  []string
	Output       io.Writer
}

type stringListFlag []string

func (values *stringListFlag) String() string { return strings.Join(*values, ",") }

func (values *stringListFlag) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return errors.New("attachment path cannot be empty")
	}
	*values = append(*values, value)
	return nil
}

func runSendCommand(name string, args []string, version string, followupOnly bool) error {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	conversation := flags.String("conversation", "local", "durable CLI conversation name")
	requestID := flags.String("request-id", "", "client-owned message identity; reuse only for a retry of the same input")
	socket := flags.String("socket", "", "explicit private Unix socket (no local workspace discovery)")
	stream := flags.Bool("stream", false, "print response deltas as they arrive")
	jsonOutput := flags.Bool("json", false, "emit response events as NDJSON")
	stdin := flags.Bool("stdin", false, "read the message body from standard input")
	var attachments stringListFlag
	flags.Var(&attachments, "attach", "copy a file into Spynel and attach it (repeatable)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *stream && *jsonOutput {
		return errors.New("--stream and --json are mutually exclusive; JSON output already streams every event")
	}
	if strings.TrimSpace(*conversation) == "" {
		return fmt.Errorf("%s conversation name cannot be empty", name)
	}
	text := ""
	var err error
	if *stdin || len(flags.Args()) > 0 || len(attachments) == 0 {
		text, err = cliMessageText(flags.Args(), *stdin, os.Stdin)
	}
	if err != nil {
		return fmt.Errorf("usage: spynel %s [--config PATH] [--conversation NAME] [--stream|--json] [--stdin] <text>: %w", name, err)
	}
	return runMessageMode(*configPath, *conversation, text, version, messageRunOptions{
		RequestID: *requestID, Socket: *socket,
		JSON: *jsonOutput, Stream: *stream, FollowupOnly: followupOnly,
		Attachments: append([]string(nil), attachments...), Output: os.Stdout,
	})
}

func runEventsCommand(args []string) error {
	flags := flag.NewFlagSet("events", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	socket := flags.String("socket", "", "explicit private Unix socket")
	conversation := flags.String("conversation", "local", "durable CLI conversation name")
	after := flags.String("after", "", "reconnect after this processed event/checkpoint cursor")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *socket != "" && *configPath != "" {
		return errors.New("usage: spynel events [--config PATH|--socket PATH] [--conversation NAME] [--after CURSOR]")
	}
	if err := app.ValidateConversationName(*conversation); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var client *localapi.Client
	var err error
	if *socket != "" {
		client, err = localapi.NewSocketClient(*socket)
	} else {
		var cfg config.Config
		cfg, err = config.Load(*configPath)
		if err == nil {
			var active bool
			client, active, err = activeWorkspaceClient(ctx, cfg)
			if err == nil && !active {
				err = errors.New("events requires a running primary; start spynel serve first")
			}
		}
	}
	if err != nil {
		return err
	}
	return client.Events(ctx, *conversation, *after, func(event localapi.EventEnvelope) error { return json.NewEncoder(os.Stdout).Encode(event) })
}

func runNotifyCommand(args []string, version string) error {
	flags := flag.NewFlagSet("notify", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	workdir := flags.String("workdir", "", "absolute Spynel workspace path")
	origin := flags.String("origin", "", "stable channel/conversation origin")
	fallbackOrigin := flags.String("fallback-origin", "", "explicit owner-established same-operator fallback origin")
	escalationKey := flags.String("escalation-key", "", "send to the explicit fallback for this stable unanswered-decision reference")
	cancelID := flags.String("cancel", "", "retire retries for this exact notification event ID, preserving delivery evidence")
	recentAuthorized := flags.Bool("recent-authorized", false, "route to the most recently active unambiguous authorized conversation")
	message := flags.String("message", "", "notification message")
	stdin := flags.Bool("stdin", false, "read the notification from standard input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	messageSet := false
	flags.Visit(func(current *flag.Flag) {
		if current.Name == "message" {
			messageSet = true
		}
	})
	var text string
	var err error
	if *cancelID != "" {
		if *recentAuthorized || *fallbackOrigin != "" || *escalationKey != "" || messageSet || *stdin || len(flags.Args()) != 0 {
			return errors.New("--cancel requires only --origin and an event ID; message and routing options cannot be combined")
		}
	} else {
		text, err = notificationMessageText(flags.Args(), *stdin, messageSet, *message, os.Stdin)
		if err != nil {
			return fmt.Errorf("usage: spynel notify [--workdir PATH|--config PATH] (--origin CHANNEL/CONVERSATION|--recent-authorized) --message MESSAGE: %w", err)
		}
	}
	if (strings.TrimSpace(*origin) == "") == !*recentAuthorized {
		return errors.New("exactly one of --origin or --recent-authorized is required")
	}
	if *escalationKey != "" && (*recentAuthorized || strings.TrimSpace(*fallbackOrigin) == "") {
		return errors.New("--escalation-key requires --origin and --fallback-origin")
	}
	if *workdir != "" && *configPath != "" {
		return errors.New("--workdir and --config are mutually exclusive")
	}
	if *workdir != "" {
		absolute, absErr := filepath.Abs(*workdir)
		if absErr != nil {
			return absErr
		}
		*configPath = config.PathForRoot(absolute)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *workdir != "" {
		absolute, _ := filepath.Abs(*workdir)
		if filepath.Clean(cfg.Root) != filepath.Clean(absolute) {
			return errors.New("--workdir must identify the loaded Spynel workspace root")
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var id string
	var state string
	if client, active, clientErr := activeWorkspaceClient(ctx, cfg); clientErr != nil {
		return clientErr
	} else if active {
		if *cancelID != "" {
			state, err = client.CancelNotification(ctx, *origin, *cancelID)
		} else if *recentAuthorized {
			if strings.TrimSpace(*fallbackOrigin) != "" {
				return errors.New("--fallback-origin requires --origin")
			}
			id, err = client.NotifyRecentAuthorized(ctx, text)
		} else if *escalationKey != "" {
			id, err = client.NotifyEscalation(ctx, *origin, *fallbackOrigin, *escalationKey, text)
		} else {
			id, err = client.NotifyWithFallback(ctx, *origin, *fallbackOrigin, text)
		}
	} else {
		service, buildErr := buildService(cfg, version)
		if buildErr != nil {
			return buildErr
		}
		defer service.Close()
		if *cancelID != "" {
			state, err = service.CancelNotification(ctx, *origin, *cancelID)
		} else if *recentAuthorized {
			if strings.TrimSpace(*fallbackOrigin) != "" {
				return errors.New("--fallback-origin requires --origin")
			}
			id, err = service.NotifyRecentAuthorized(ctx, text)
		} else if *escalationKey != "" {
			id, err = service.NotifyEscalation(ctx, *origin, *fallbackOrigin, *escalationKey, text)
		} else {
			id, err = service.NotifyWithFallback(ctx, *origin, *fallbackOrigin, text)
		}
	}
	if err != nil {
		return err
	}
	if *cancelID != "" {
		fmt.Printf("notification %s: %s; no further retries (prior sends are not retracted)\n", *cancelID, state)
	} else {
		fmt.Println("queued notification " + id)
	}
	return nil
}

func notificationMessageText(arguments []string, stdin, messageSet bool, message string, input io.Reader) (string, error) {
	if messageSet {
		if stdin || len(arguments) > 0 {
			return "", errors.New("--message cannot be combined with positional text or --stdin")
		}
		text := strings.TrimSpace(message)
		if text == "" {
			return "", errors.New("--message cannot be empty")
		}
		return text, nil
	}
	return cliMessageText(arguments, stdin, input)
}

func cliMessageText(arguments []string, stdin bool, input io.Reader) (string, error) {
	if stdin && len(arguments) > 0 {
		return "", errors.New("message text and --stdin cannot be used together")
	}
	if stdin {
		data, err := io.ReadAll(io.LimitReader(input, maxCLIInputBytes+1))
		if err != nil {
			return "", err
		}
		if len(data) > maxCLIInputBytes {
			return "", fmt.Errorf("standard input exceeds %d bytes", maxCLIInputBytes)
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			return "", errors.New("standard input is empty")
		}
		return text, nil
	}
	text := strings.TrimSpace(strings.Join(arguments, " "))
	if text == "" {
		return "", errors.New("message text is required")
	}
	return text, nil
}

func runFrameworkCLICommand(command string, args []string, version string) error {
	name := command
	if name == "" {
		name = "command"
	}
	if command == "tasks" || command == "goals" {
		args = workflowListAliasArgs(args)
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	conversation := flags.String("conversation", "local", "durable CLI conversation name")
	jsonOutput := flags.Bool("json", false, "emit response events as NDJSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*conversation) == "" {
		return errors.New("command conversation name cannot be empty")
	}
	arguments := flags.Args()
	if command == "" {
		if len(arguments) == 0 {
			return errors.New("usage: spynel command [--config PATH] [--conversation NAME] [--json] <name> [arguments]")
		}
		command = arguments[0]
		arguments = arguments[1:]
	}
	command = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(command), "/"))
	for _, visual := range []string{"theme", "title", "welcome", "resume", "primary", "quit", "exit"} {
		if command == visual {
			return fmt.Errorf("/%s is interactive-TUI-specific and is not exposed by the plain CLI", command)
		}
	}
	text := "/" + command
	if len(arguments) > 0 {
		text += " " + strings.Join(arguments, " ")
	}
	return runFrameworkMessageMode(*configPath, *conversation, text, version, messageRunOptions{JSON: *jsonOutput, Output: os.Stdout})
}

// workflowListAliasArgs keeps list-specific options in the slash-command
// payload while still allowing the plain CLI's shared flags before them. Go's
// flag parser stops at the inserted view token and leaves the rest untouched.
func workflowListAliasArgs(args []string) []string {
	for index := 0; index < len(args); index++ {
		argument := args[index]
		switch {
		case argument == "--config" || argument == "--conversation":
			if index+1 >= len(args) {
				return args
			}
			index++
		case argument == "--json" || strings.HasPrefix(argument, "--config=") || strings.HasPrefix(argument, "--conversation=") || strings.HasPrefix(argument, "--json="):
			continue
		case strings.HasPrefix(argument, "-"):
			result := make([]string, 0, len(args)+1)
			result = append(result, args[:index]...)
			result = append(result, "open")
			result = append(result, args[index:]...)
			return result
		default:
			return args
		}
	}
	return args
}

// runFrameworkMessageMode routes shared slash commands through the owner when
// present. Only explicit catalog inspection needs a local adapter.
func runFrameworkMessageMode(configPath, conversation, text, version string, options messageRunOptions) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if client, active, clientErr := activeWorkspaceClient(ctx, cfg); clientErr != nil {
		return clientErr
	} else if active {
		return runMessageWithOutput(ctx, client.Handle, conversation, text, options)
	}
	service, err := buildService(cfg, version)
	if err != nil {
		return err
	}
	defer service.Close()
	command, arg := core.ParseCommand("cli", text)
	definition, _ := harness.Lookup(cfg.Harness.Name)
	inspect := command == "provider" || arg == "" && (command == "model" || command == "models" || command == "effort" && definition.SupportsEffort)
	if definition.SupportsProviders && inspect {
		startup, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		_ = service.Harness.Start(startup) // The shared command reports discovery failures and manual options.
	}
	runLocal := func() error {
		return runMessageWithOutput(ctx, service.Handle, conversation, text, options)
	}
	if isCleanupCommand(text) {
		ran, fenceErr := runOwnerlessCleanup(cfg, runLocal)
		if fenceErr != nil {
			return fenceErr
		}
		if !ran {
			// Ownership may have been published after the first discovery. Join
			// that owner when it is healthy; a stale lease fails closed instead
			// of allowing a separate process-local cleanup service to proceed.
			if client, active, clientErr := activeWorkspaceClient(ctx, cfg); clientErr != nil {
				return clientErr
			} else if active {
				return runMessageWithOutput(ctx, client.Handle, conversation, text, options)
			}
			return errors.New("cleanup is temporarily unavailable while workspace ownership changes; retry shortly")
		}
		return nil
	}
	if err := runLocal(); err != nil {
		return err
	}
	select {
	case result := <-service.UpdateRequests():
		request := &updateRequest{standalone: service.Updates != nil && service.Updates.InstallRoot != "", result: result, manager: service.Updates, args: []string{"version"}}
		if options.JSON {
			request.args = append(request.args, "--quiet")
		}
		return request
	default:
		return nil
	}
}

func isCleanupCommand(text string) bool {
	fields := strings.Fields(text)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/cleanup")
}

func runOwnerlessCleanup(cfg config.Config, action func() error) (bool, error) {
	election, err := instance.New(cfg.StatePath())
	if err != nil {
		return false, err
	}
	return election.RunWhileNoPrimaryLease(action)
}

func runStatusCLICommand(args []string, version string, output io.Writer) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	conversation := flags.String("conversation", "local", "durable CLI conversation name")
	jsonOutput := flags.Bool("json", false, "emit structured JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*conversation) == "" {
		return errors.New("usage: spynel status [--config PATH] [--conversation NAME] [--json]")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var status app.StatusSnapshot
	if client, active, clientErr := activeWorkspaceClient(ctx, cfg); clientErr != nil {
		return clientErr
	} else if active {
		status, err = client.Status(ctx, *conversation)
	} else {
		service, buildErr := buildService(cfg, version)
		if buildErr != nil {
			return buildErr
		}
		defer service.Close()
		status, err = service.Status(core.Message{Channel: "cli", Conversation: *conversation, Sender: "cli"})
	}
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(output).Encode(status)
	}
	_, err = fmt.Fprintln(output, app.FormatStatus(status))
	return err
}

type conversationListRecord struct {
	Channel      string    `json:"channel"`
	Conversation string    `json:"conversation"`
	UpdatedAt    time.Time `json:"updated_at"`
	LastRole     string    `json:"last_role,omitempty"`
	Preview      string    `json:"preview,omitempty"`
	Path         string    `json:"path"`
}

type conversationTail struct {
	Channel      string          `json:"channel"`
	Conversation string          `json:"conversation"`
	Path         string          `json:"path"`
	Entries      []history.Entry `json:"entries"`
}

type conversationBranch struct {
	SourceChannel      string `json:"source_channel"`
	SourceConversation string `json:"source_conversation"`
	Channel            string `json:"channel"`
	Conversation       string `json:"conversation"`
	Path               string `json:"path"`
}

func runConversationCommand(args []string, output io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: spynel conversations <list|show|resume> [options]")
	}
	switch strings.ToLower(args[0]) {
	case "list", "ls":
		return listCLIConversations(args[1:], output)
	case "show", "get":
		return showCLIConversation(args[1:], output)
	case "resume", "branch":
		return resumeCLIConversation(args[1:], output)
	default:
		return errors.New("usage: spynel conversations <list|show|resume> [options]")
	}
}

func listCLIConversations(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("conversations list", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	limit := flags.Int("limit", defaultConversationLimit, "maximum conversations")
	jsonOutput := flags.Bool("json", false, "emit a JSON array")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *limit < 1 || *limit > 1000 {
		return errors.New("usage: spynel conversations list [--config PATH] [--limit 1..1000] [--json]")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	conversations, err := history.New(cfg.StatePath("history")).List(*limit)
	if err != nil {
		return err
	}
	records := make([]conversationListRecord, 0, len(conversations))
	for _, conversation := range conversations {
		records = append(records, conversationListRecord{
			Channel: conversation.Channel, Conversation: conversation.Conversation,
			UpdatedAt: conversation.UpdatedAt, LastRole: conversation.LastRole,
			Preview: conversation.Preview, Path: conversation.Path,
		})
	}
	if *jsonOutput {
		return json.NewEncoder(output).Encode(records)
	}
	if len(records) == 0 {
		_, err = fmt.Fprintln(output, "No saved conversations.")
		return err
	}
	if _, err := fmt.Fprintln(output, "CHANNEL\tCONVERSATION\tUPDATED\tLAST\tPREVIEW"); err != nil {
		return err
	}
	for _, record := range records {
		preview := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(record.Preview)
		if _, err := fmt.Fprintf(output, "%s\t%s\t%s\t%s\t%s\n", record.Channel, record.Conversation, record.UpdatedAt.Format(time.RFC3339), record.LastRole, preview); err != nil {
			return err
		}
	}
	return nil
}

func showCLIConversation(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("conversations show", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	tail := flags.Int("tail", 50, "maximum newest entries")
	characters := flags.Int("chars", 500000, "maximum formatted characters")
	jsonOutput := flags.Bool("json", false, "emit structured JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 2 || *tail < 1 || *tail > maxCLIConversationTail || *characters < 1 || *characters > maxCLIConversationRunes {
		return fmt.Errorf("usage: spynel conversations show [--config PATH] [--tail 1..%d] [--chars 1..%d] [--json] <channel> <conversation>", maxCLIConversationTail, maxCLIConversationRunes)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	channelName, conversation := flags.Arg(0), flags.Arg(1)
	store := history.New(cfg.StatePath("history"))
	entries, path, err := store.RecentEntries(channelName, conversation, *tail, *characters)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("conversation %s/%s does not exist", channelName, conversation)
		}
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(output).Encode(conversationTail{Channel: channelName, Conversation: conversation, Path: path, Entries: entries})
	}
	if _, err := fmt.Fprintln(output, "History: "+path); err != nil {
		return err
	}
	for _, entry := range entries {
		label := entry.Role
		if entry.Sender != "" {
			label += " (" + entry.Sender + ")"
		}
		if _, err := fmt.Fprintf(output, "[%s] %s: %s\n", entry.At.Format(time.RFC3339), label, entry.Content); err != nil {
			return err
		}
	}
	return nil
}

func resumeCLIConversation(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("conversations resume", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to .spynel/config.yaml")
	jsonOutput := flags.Bool("json", false, "emit structured JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return errors.New("usage: spynel conversations resume [--config PATH] [--json] <channel> <conversation>")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	sourceChannel, sourceConversation := flags.Arg(0), flags.Arg(1)
	conversation, path, err := history.New(cfg.StatePath("history")).BranchTo(sourceChannel, sourceConversation, "cli")
	if err != nil {
		return err
	}
	branch := conversationBranch{
		SourceChannel: sourceChannel, SourceConversation: sourceConversation,
		Channel: "cli", Conversation: conversation, Path: path,
	}
	if *jsonOutput {
		return json.NewEncoder(output).Encode(branch)
	}
	_, err = fmt.Fprintln(output, conversation)
	return err
}

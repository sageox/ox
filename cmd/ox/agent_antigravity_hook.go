package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/antigravitypaths"
)

// antigravityHookPayload decodes the camelCase JSON object Antigravity writes
// to every hook command's stdin (see Antigravity docs/hooks.md).
type antigravityHookPayload struct {
	ConversationID string   `json:"conversationId"`
	WorkspacePaths []string `json:"workspacePaths"`
	TranscriptPath string   `json:"transcriptPath"`
	ModelName      string   `json:"modelName"`
	LastUserInput  string   `json:"lastUserInput"`
	HookEventName  string   `json:"hookEventName"`
	CWD            string   `json:"cwd"`
	Error          string   `json:"error"`
	ToolCall       *struct {
		ID   string         `json:"id"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"toolCall"`
}

// antigravityHookOutput is the JSON response shape Antigravity requires on
// stdout for SessionStart and PreInvocation hooks.
type antigravityHookOutput struct {
	InjectSteps []antigravityInjectStep `json:"injectSteps,omitempty"`
}

type antigravityInjectStep struct {
	SystemMessage *antigravitySystemMessage `json:"systemMessage,omitempty"`
}

type antigravitySystemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

// runAntigravityAgentHook handles `AGENT_ENV=antigravity ox agent hook <event>`.
//
// Antigravity differs from Claude Code in three ways handled here:
//  1. Hook stdin keys are camelCase (conversationId, transcriptPath,
//     workspacePaths, lastUserInput, toolCall).
//  2. Hook commands run with cwd set to the directory containing hooks.json
//     (e.g. ~/.gemini/config for user-level hooks), so the project root is
//     resolved from payload cwd / workspacePaths first.
//  3. Every hook must print a valid JSON object to stdout: SessionStart and
//     PreInvocation inject context via {"injectSteps":[{"systemMessage":...}]},
//     while PostToolUse and Stop emit "{}".
func runAntigravityAgentHook(eventName string, input *agentx.HookInput, out io.Writer) error {
	payload, normalized := normalizeAntigravityHookInput(input, eventName)

	projectRoot := resolveAntigravityProjectRoot(payload)
	if projectRoot == "" || !config.IsInitialized(projectRoot) {
		slog.Debug("hook: antigravity project not initialized", "event", eventName, "cwd", payload.CWD)
		return writeAntigravityJSON(out, antigravityHookOutput{})
	}

	phase := resolvePhase(string(prime.AgentTypeAntigravity), eventName)
	if phase == "" {
		slog.Debug("hook: unknown antigravity event", "event", eventName)
		return writeAntigravityJSON(out, antigravityHookOutput{})
	}
	if !activePhaseBehavior[phase] {
		return writeAntigravityJSON(out, antigravityHookOutput{})
	}

	if phase == phaseStart {
		// Writes only agy's settings file, never out: stdout stays one JSON object.
		ensureAntigravityStatusLine()
	}

	var marker *SessionMarker
	if normalized != nil && normalized.SessionID != "" {
		marker, _ = ReadSessionMarker(normalized.SessionID)
	}

	var captured bytes.Buffer
	ctxOut := io.Discard
	canInject := phase == phaseStart || phase == phasePrompt
	if canInject {
		ctxOut = &captured
	}

	ctx := &HookContext{
		Phase:       phase,
		AgentType:   string(prime.AgentTypeAntigravity),
		Input:       normalized,
		Marker:      marker,
		ProjectRoot: projectRoot,
		Out:         ctxOut,
	}

	if err := dispatchPhase(ctx); err != nil {
		slog.Debug("hook: antigravity phase failed", "event", eventName, "phase", phase, "error", err)
		// Emit a single empty JSON object and exit 0 so the hook wrapper's
		// `|| echo '{}'` fallback does not append a second JSON document.
		return writeAntigravityJSON(out, antigravityHookOutput{})
	}

	var resp antigravityHookOutput
	if canInject {
		if text := strings.TrimSpace(captured.String()); text != "" {
			resp.InjectSteps = []antigravityInjectStep{{
				SystemMessage: &antigravitySystemMessage{SystemMessage: text},
			}}
		}
	}
	return writeAntigravityJSON(out, resp)
}

func normalizeAntigravityHookInput(input *agentx.HookInput, eventName string) (antigravityHookPayload, *agentx.HookInput) {
	var payload antigravityHookPayload
	if input == nil {
		input = &agentx.HookInput{HookEventName: eventName}
	}
	if len(input.RawBytes) > 0 {
		_ = json.Unmarshal(input.RawBytes, &payload)
	}

	convID := strings.TrimSpace(payload.ConversationID)
	if convID == "" {
		convID = strings.TrimSpace(input.SessionID)
	}
	if convID == "" {
		convID = strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	}

	normalized := *input
	normalized.SessionID = convID
	if payload.HookEventName != "" {
		normalized.HookEventName = payload.HookEventName
	} else if normalized.HookEventName == "" {
		normalized.HookEventName = eventName
	}
	cwd := strings.TrimSpace(payload.CWD)
	if cwd == "" && len(payload.WorkspacePaths) > 0 {
		cwd = strings.TrimSpace(payload.WorkspacePaths[0])
	}
	if payload.ToolCall != nil {
		if payload.ToolCall.Name != "" {
			normalized.ToolName = payload.ToolCall.Name
		}
		if len(payload.ToolCall.Args) > 0 {
			if b, err := json.Marshal(payload.ToolCall.Args); err == nil {
				normalized.ToolInput = json.RawMessage(b)
			}
		}
	}
	if payload.Error != "" {
		normalized.ToolError = payload.Error
	}

	// Preserve all original keys while adding canonical snake_case fields so
	// downstream helpers (prime, hookTranscript, extractPromptText) read them
	// without knowing about Antigravity's camelCase schema.
	fields := map[string]any{}
	if len(input.RawBytes) > 0 {
		_ = json.Unmarshal(input.RawBytes, &fields)
	}
	for key := range fields {
		if strings.EqualFold(key, "transcript_path") {
			delete(fields, key)
		}
	}
	if convID != "" {
		fields["session_id"] = convID
	}
	if safePath, ok := validateAntigravityTranscriptHint(payload.TranscriptPath, convID); ok {
		fields["transcript_path"] = safePath
	}
	if payload.LastUserInput != "" {
		fields["prompt"] = payload.LastUserInput
	}
	if cwd != "" {
		fields["cwd"] = cwd
	}
	if normalized.ToolName != "" {
		fields["tool_name"] = normalized.ToolName
	}
	if normalized.HookEventName != "" {
		fields["hook_event_name"] = normalized.HookEventName
	}
	if b, err := json.Marshal(fields); err == nil {
		normalized.RawBytes = b
	}

	return payload, &normalized
}

// validateAntigravityTranscriptHint ensures a hook-supplied transcriptPath sits
// inside an allowed Antigravity brain root, traverses no symlinks, and matches
// convID when present. Untrusted paths are dropped rather than forwarded.
func validateAntigravityTranscriptHint(rawPath, convID string) (string, bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", false
	}
	pathID, ok := antigravitypaths.ConversationIDFromTranscriptPath(p)
	if !ok {
		return "", false
	}
	if convID != "" && pathID != convID {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	safe, err := adapters.SafeSessionFilePath("antigravity", p, home)
	if err != nil {
		return "", false
	}
	return safe, true
}

// resolveAntigravityProjectRoot finds the initialized SageOx repository root
// for an Antigravity hook invocation, enforcing single-repo containment when
// workspacePaths is present so multi-repo workspaces never cross Ledgers.
func resolveAntigravityProjectRoot(payload antigravityHookPayload) string {
	var workspaces []string
	for _, ws := range payload.WorkspacePaths {
		if trimmed := strings.TrimSpace(ws); trimmed != "" {
			workspaces = append(workspaces, trimmed)
		}
	}
	cwd := strings.TrimSpace(payload.CWD)

	if len(workspaces) > 0 {
		anchor := workspaces[0]
		if cwd != "" {
			anchor = cwd
		}
		root := findInitializedProjectRootFrom(anchor)
		if root == "" {
			return ""
		}
		if !antigravitypaths.WorkspacesMatchRepo(workspaces, root) {
			return ""
		}
		if cwd != "" && !antigravitypaths.WorkspacesMatchRepo([]string{cwd}, root) {
			return ""
		}
		return root
	}

	if cwd != "" {
		return findInitializedProjectRootFrom(cwd)
	}

	// Workspace-less conversations (neither cwd nor workspacePaths supplied)
	// cannot establish repository ownership; never fall back to ambient
	// process cwd or OX_PROJECT_ROOT.
	return ""
}

func findInitializedProjectRootFrom(startDir string) string {
	startDir = strings.TrimSpace(startDir)
	if startDir == "" || !filepath.IsAbs(startDir) {
		return ""
	}
	// Resolve symlinks before walking ancestors so a symlink inside an
	// initialized repo pointing into an unrelated Git repository checks that
	// repository's real ancestors (and stops at its .git boundary) rather than
	// walking lexically into the symlink's parent repo. Refuse dangling
	// symlinks instead of falling back to their lexical parent.
	cur, ok := resolveSymlinksForWalk(startDir)
	if !ok {
		return ""
	}
	for {
		if config.IsInitialized(cur) {
			if evaled, err := filepath.EvalSymlinks(cur); err == nil {
				return evaled
			}
			return cur
		}
		// Never walk past a Git repository boundary into an initialized
		// enclosing repository (a nested uninitialized repo must not inherit
		// its parent repo's Ledger).
		if antigravitypaths.HasGitBoundary(cur) {
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func resolveSymlinksForWalk(p string) (string, bool) {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved), true
	}
	// If the path itself is an existing symlink whose target cannot be
	// resolved (dangling symlink), refuse rather than walking its lexical
	// ancestor into an unrelated repository.
	if info, lerr := os.Lstat(clean); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", false
	} else if lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
		return "", false
	}
	parent, base := filepath.Dir(clean), filepath.Base(clean)
	if parent == clean {
		return clean, true
	}
	resolvedParent, ok := resolveSymlinksForWalk(parent)
	if !ok {
		return "", false
	}
	return filepath.Join(resolvedParent, base), true
}

func writeAntigravityJSON(w io.Writer, v antigravityHookOutput) error {
	data, err := json.Marshal(v)
	if err != nil {
		_, _ = fmt.Fprintln(w, "{}")
		return err
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}

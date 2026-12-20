package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// agyMessage is a message that a conversation received from another one, as agy stores it.
type agyMessage struct {
	raw       json.RawMessage
	ID        string    `json:"id"`
	Recipient string    `json:"recipient"`
	Sender    string    `json:"sender"`
	Timestamp time.Time `json:"timestamp"`
	Content   string    `json:"content"`
	Source    struct {
		Tool struct {
			ConversationID string `json:"conversationId"`
			StepIndex      int    `json:"stepIndex"`
			ToolCall       struct {
				Name string `json:"name"`
			} `json:"toolCall"`
		} `json:"tool"`
	} `json:"sourceMetadata"`
}

func agyInbox(brain, conversation string) ([]agyMessage, error) {
	dir := filepath.Join(brain, conversation, agyGenerated, agyMessages)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("cannot list the native messages: %w", err)
	}
	var messages []agyMessage
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" || entry.Name() == "read.json" {
			continue
		}
		body, err := auditBytes(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if len(bytes.Trim(body, "\x00")) == 0 {
			continue
		}
		var message agyMessage
		if err := json.Unmarshal(body, &message); err != nil {
			return nil, fmt.Errorf("cannot decode native message %s: %w", entry.Name(), err)
		}
		message.raw = body
		messages = append(messages, message)
	}
	return messages, nil
}

// agyMission is the newest mission that the coordinator gave one child: its launch or the newest message to it.
type agyMission struct {
	child    agySubagent
	original agyInvocation
	current  agyInvocation
}

// agyMissions finds the role children of the coordinator and the newest mission of each. A child counts only when
// exactly one invocation of its role made it, at the step that its subagent record names.
func agyMissions(coordinator []agyInvocation, children []agySubagent, role string) ([]agyMission, error) {
	var missions []agyMission
	for _, child := range children {
		if child.Descriptor.TypeName != role {
			continue
		}
		var launches []agyInvocation
		for _, inv := range coordinator {
			if inv.call.Name != agyInvoke || inv.result == nil || inv.result.Index != child.SpawnStep {
				continue
			}
			if inv.call.arg("TypeName") != role || !strings.Contains(inv.result.Content, fmt.Sprintf("%q", child.ConversationID)) {
				return nil, errors.New("native child launch names another role or child")
			}
			launches = append(launches, inv)
		}
		if len(launches) != 1 {
			continue
		}
		mission := agyMission{child: child, original: launches[0], current: launches[0]}
		for _, inv := range coordinator {
			if inv.call.Name != agySend || inv.call.arg("Recipient") != child.ConversationID || inv.result == nil || inv.result.Status != agyDone {
				continue
			}
			if inv.step.Index < mission.original.step.Index {
				return nil, errors.New("native continuation precedes its original launch")
			}
			if inv.step.Index > mission.current.step.Index {
				mission.current = inv
			}
		}
		missions = append(missions, mission)
	}
	return missions, nil
}

type agyChildWork struct {
	write    string
	send     agyInvocation
	evidence []json.RawMessage
}

// agyChildMission checks the child's work since the coordinator's newest message to it: one mission input, every
// tool finished, the last write of the report is a whole write of it, and the last tool call sends the verdict back.
func agyChildMission(steps []agyStep, coordinator string, start time.Time, d nativeAuditData, marker string) (agyChildWork, error) {
	from := fmt.Sprintf("sender=%s ", coordinator)
	input := -1
	for i, step := range steps {
		if step.Type == agySystem && strings.Contains(step.Content, from) && !step.CreatedAt.Before(start) {
			if input >= 0 {
				return agyChildWork{}, errors.New("multiple native audit mission inputs")
			}
			input = i
		}
	}
	if input < 0 {
		return agyChildWork{}, errors.New("native child has no current mission input")
	}
	var work agyChildWork
	for _, step := range steps[input:] {
		work.evidence = append(work.evidence, step.raw)
	}
	invocations := agyInvocations(steps[input:])
	for i, inv := range invocations {
		if inv.result == nil || inv.result.Status != agyDone {
			return agyChildWork{}, errors.New("current native audit mission has unfinished tools")
		}
		if inv.call.Name == agySend && inv.call.arg("Recipient") == coordinator {
			if i != len(invocations)-1 {
				return agyChildWork{}, errors.New("native child has work after the selected completion")
			}
			work.send = inv
			continue
		}
		if target, writes := agyAuditWrite(inv.call, d); target {
			work.write = ""
			if writes {
				work.write = fmt.Sprintf("%d:%d", inv.step.Index, inv.index)
			}
		}
	}
	if work.write == "" || work.send.result == nil || !nativeAuditVerdict(work.send.call.arg("Message"), d, marker) {
		return agyChildWork{}, errors.New("current native audit mission lacks a completed report write and exact verdict")
	}
	return work, nil
}

// agyAuditWrite reports whether the call targets the report, and whether it writes exactly the report.
func agyAuditWrite(call agyCall, d nativeAuditData) (bool, bool) {
	path := call.path()
	if path == "" || auditPath(path, d) != d.report {
		return false, false
	}
	if call.kind() != "write" {
		return true, false
	}
	return true, call.arg("Content", "CodeContent") == string(d.body)
}

func (a Activity) antigravityAudit(ctx context.Context, d nativeAuditData) (domain.NativeAudit, error) {
	coordinator, err := AntigravityConversation(d.run)
	if err != nil {
		return domain.NativeAudit{}, err
	}
	if !agyID.MatchString(coordinator) {
		return domain.NativeAudit{}, errors.New("invalid native coordinator id")
	}
	brain, err := filepath.EvalSymlinks(a.AntigravityBrain)
	if err != nil {
		return domain.NativeAudit{}, fmt.Errorf("cannot resolve native brain folder: %w", err)
	}
	body, err := auditBytes(agyTranscriptPath(brain, coordinator))
	if err != nil {
		return domain.NativeAudit{}, err
	}
	steps, err := parseAgySteps(body)
	if err != nil {
		return domain.NativeAudit{}, err
	}
	children, err := agyChildren(brain, coordinator)
	if err != nil {
		return domain.NativeAudit{}, err
	}
	missions, err := agyMissions(agyInvocations(steps), children, d.role)
	if err != nil {
		return domain.NativeAudit{}, err
	}
	if d.originalRole {
		count := 0
		for _, child := range children { if child.Descriptor.TypeName == d.role { count++ } }
		if len(missions) != 1 || count != 1 { return domain.NativeAudit{}, errors.New("original migration role is missing or ambiguous") }
	}
	inbox, err := agyInbox(brain, coordinator)
	if err != nil {
		return domain.NativeAudit{}, err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(d.body))
	marker := nativeAuditMarker(d, hash)
	var verified []domain.NativeAudit
	for _, mission := range missions {
		if ctx.Err() != nil {
			return domain.NativeAudit{}, fmt.Errorf("native audit cancelled: %w", ctx.Err())
		}
		start := mission.current.step.CreatedAt
		if start.IsZero() || d.after > 0 && start.UnixMilli() <= d.after {
			continue
		}
		child := mission.child.ConversationID
		childBody, err := auditBytes(agyTranscriptPath(brain, child))
		if err != nil {
			return domain.NativeAudit{}, err
		}
		childSteps, err := parseAgySteps(childBody)
		if err != nil {
			return domain.NativeAudit{}, err
		}
		work, err := agyChildMission(childSteps, coordinator, start, d, marker)
		if err != nil {
			continue
		}
		var notices []agyMessage
		for _, message := range inbox {
			if work.send.result != nil && message.Sender == child && message.Recipient == coordinator && message.Source.Tool.ConversationID == child &&
				message.Source.Tool.ToolCall.Name == agySend && message.Source.Tool.StepIndex == work.send.result.Index &&
				message.Content == work.send.call.arg("Message") && !message.Timestamp.Before(start) {
				notices = append(notices, message)
			}
		}
		if len(notices) != 1 {
			continue
		}
		notice := notices[0]
		evidence, err := json.Marshal([]any{mission.original.step.raw, mission.original.result.raw, mission.current.step.raw, work.evidence, notice.raw})
		if err != nil {
			return domain.NativeAudit{}, fmt.Errorf("cannot bind native mission evidence: %w", err)
		}
		audit := domain.NativeAudit{
			EvidenceHash: fmt.Sprintf("%x", sha256.Sum256(evidence)),
			Harness:      domain.HarnessAntigravity,
			Coordinator:  coordinator,
			Child:        child,
			Invocation:   fmt.Sprintf("%d:%d", mission.current.step.Index, mission.current.index),
			Write:        fmt.Sprintf("%s:%s", child, work.write),
			Completion:   notice.ID,
			Report:       d.report,
			ReportHash:   hash,
		}
		if d.outcome != "" || d.after > 0 {
			audit.StartedAt, audit.CompletedAt, audit.Evidence = start.UnixMilli(), notice.Timestamp.UnixMilli(), string(evidence)
		}
		verified = append(verified, audit)
	}
	if len(verified) != 1 {
		return domain.NativeAudit{}, errors.New("missing or ambiguous completed native role audit; asynchronous launch alone is not completion")
	}
	return verified[0], nil
}

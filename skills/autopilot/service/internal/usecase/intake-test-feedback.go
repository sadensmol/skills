package usecase

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const recoveryItemTimeout = 30 * time.Second

func bugSourceNumber(description, source string) int {
	number := 0
	for _, line := range strings.Split(description, "\n") {
		if heading, ok := strings.CutPrefix(line, "## Bug "); ok {
			number, _ = strconv.Atoi(heading)
		}
		if strings.HasPrefix(line, "Slack: ") && strings.Contains(line, source) { return number }
	}
	return 0
}

func (i *Intake) closeTestBugCards(ctx context.Context, req domain.IntakeRequest) error {
	cards, err := i.d.Requests.TestBugCards(ctx, req.ChannelID, req.RequestTS, req.Issue.Key)
	if err != nil { return fmt.Errorf("cannot find cards of started fix: %w", err) }
	state := fmt.Sprintf("Fix accepted: %s covers every recorded report in this test thread.", req.Issue.Key)
	if req.FixRequested == domain.FixAutomatic { state = fmt.Sprintf("Auto fix accepted: %s covers every recorded report in this test thread.", req.Issue.Key) }
	var firstErr error
	for _, card := range cards {
		if card.ReplyCardText == "" { continue }
		if err := i.d.Slack.CloseCard(ctx, slackpost.CardLocation{ChannelID: req.ChannelID, ThreadTS: req.RequestTS, TS: card.ReplyCardTS}, state); err != nil {
			if firstErr == nil { firstErr = fmt.Errorf("cannot close card of started fix: %w", err) }
			continue
		}
		receipt, err := i.d.Requests.Find(ctx, card.ChannelID, card.RequestTS)
		if err != nil { return fmt.Errorf("cannot read closed bug card receipt: %w", err) }
		receipt.ReplyCardText = ""
		if err := i.d.Requests.SetTestReplyDelivery(ctx, receipt, i.d.Now()); err != nil { return err }
	}
	if firstErr != nil { return firstErr }
	if req.State != domain.IntakeDone { return nil }
	req.FixRequested = domain.FixNone
	return i.d.Requests.SetFixRequested(ctx, req, i.d.Now())
}

func (i *Intake) ReconcileTestFix(ctx context.Context, key domain.IssueKey, diagnose bool) (string, error) {
	i.testMu.Lock()
	defer i.testMu.Unlock()
	req, err := i.d.Requests.TestByIssue(ctx, key)
	if err != nil { return "", fmt.Errorf("cannot find the original test thread: %w", err) }
	run, err := i.d.Runs.FindByKey(ctx, key)
	if err != nil { return "", fmt.Errorf("cannot find the existing fix run: %w", err) }
	product, served := i.d.ChannelProducts[req.ChannelID]
	if !served || run.ChannelID != req.ChannelID || run.Product != product.SlackChannel {
		return "", errors.New("the test and fix run do not belong to the same served project")
	}
	cards, err := i.d.Requests.TestBugCards(ctx, req.ChannelID, req.RequestTS, req.Issue.Key)
	if err != nil { return "", fmt.Errorf("cannot find test report cards: %w", err) }
	if diagnose {
		var report strings.Builder
		fmt.Fprintf(&report, "%s original test thread %s; %d stored report cards\n", key, req.RequestTS, len(cards))
		for _, card := range cards {
			summary, err := i.d.Slack.CardSummary(ctx, slackpost.CardLocation{ChannelID: req.ChannelID, ThreadTS: req.RequestTS, TS: card.ReplyCardTS})
			if err != nil { return "", fmt.Errorf("cannot read test report card %s: %w", card.ReplyCardTS, err) }
			fmt.Fprintf(&report, "report card %s pending=%t: %s\n", card.ReplyCardTS, card.ReplyCardText != "", summary)
		}
		return report.String(), nil
	}
	if req.FixRequested == domain.FixNone && req.State != domain.IntakeDone {
		return "", errors.New("the original test thread has no accepted Fix to reconcile")
	}
	if err := i.fix(ctx, controllerslack.Message{ChannelID: req.ChannelID, ThreadTS: req.RequestTS}, product, req); err != nil { return "", err }
	current, err := i.d.Requests.Find(ctx, req.ChannelID, req.RequestTS)
	if err != nil { return "", fmt.Errorf("cannot read reconciled test Fix: %w", err) }
	if current.State != domain.IntakeDone || current.FixRequested != domain.FixNone {
		return "", errors.New("test Fix still waits for report classification or card repair")
	}
	return fmt.Sprintf("reconciled %s original test thread %s: every report control closed with Slack readback; existing run and proofs unchanged", key, req.RequestTS), nil
}

func (i *Intake) acknowledgeTestReply(ctx context.Context, m controllerslack.Message, receipt domain.IntakeRequest) error {
	if receipt.ReplyAcknowledged { return nil }
	text := "I have your message. I will review it and reply here."
	if domain.DetectLanguage(m.Text) == domain.LanguageRussian {
		text = "Сообщение получил. Проверю и отвечу здесь."
	}
	if err := i.d.Slack.Thread(ctx, m.ChannelID, m.ThreadTS, text); err != nil {
		return fmt.Errorf("cannot acknowledge test reply %s: %w", m.TS, err)
	}
	receipt.ReplyAcknowledged = true
	return i.d.Requests.SetTestReplyDelivery(ctx, receipt, i.d.Now())
}

func (i *Intake) deliverTestResult(ctx context.Context, m controllerslack.Message, receipt domain.IntakeRequest) error {
	if err := i.d.Slack.Thread(ctx, m.ChannelID, m.ThreadTS, receipt.ReplyAnswer); err != nil {
		return fmt.Errorf("cannot deliver test result %s: %w", m.TS, err)
	}
	if err := i.d.Requests.SetState(ctx, m.ChannelID, m.TS, domain.IntakeAnswered, i.d.Now()); err != nil {
		return fmt.Errorf("cannot record test result delivery %s: %w", m.TS, err)
	}
	return nil
}

func (i *Intake) pendingTestReports(ctx context.Context, channelID, threadTS string) (bool, error) {
	pending, err := i.d.Requests.PendingTestIntake(ctx)
	if err != nil { return false, fmt.Errorf("cannot check pending test reports: %w", err) }
	for _, req := range pending {
		if req.ChannelID == channelID && req.ReplyThreadTS == threadTS { return true, nil }
	}
	kept, err := i.d.Requests.Kept(ctx, time.Time{})
	if err != nil { return false, fmt.Errorf("cannot check received test messages: %w", err) }
	for _, m := range kept {
		if m.ChannelID != channelID || m.ThreadTS != threadTS { continue }
		receipt, err := i.d.Requests.Find(ctx, m.ChannelID, m.TS)
		if errors.Is(err, domain.ErrNotFound) { return true, nil }
		if err != nil { return false, fmt.Errorf("cannot check test message receipt: %w", err) }
		if receipt.State != domain.IntakeAnswered { return true, nil }
	}
	return false, nil
}

func (i *Intake) recoverTestIntake(ctx context.Context) error {
	var errs []error
	var messages []domain.TakenMessage
	seen := map[domain.TakenMessage]bool{}
	threads := map[domain.TakenMessage]bool{}
	kept, err := i.d.Requests.Kept(ctx, time.Time{})
	if err != nil { errs = append(errs, fmt.Errorf("cannot list received test messages: %w", err)) }
	for _, m := range kept {
		if _, served := i.d.ChannelProducts[m.ChannelID]; !served { continue }
		if m.ThreadTS == "" { continue }
		itemCtx, cancel := context.WithTimeout(ctx, recoveryItemTimeout)
		parent, err := i.d.Requests.Find(itemCtx, m.ChannelID, m.ThreadTS)
		cancel()
		if errors.Is(err, domain.ErrNotFound) { continue }
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot find received test thread %s/%s: %w", m.ChannelID, m.ThreadTS, err))
			continue
		}
		if parent.TestRepo == "" { continue }
		seen[m] = true
		messages = append(messages, m)
		threads[domain.TakenMessage{ChannelID: m.ChannelID, TS: m.ThreadTS}] = true
	}
	pending, err := i.d.Requests.PendingTestIntake(ctx)
	if err != nil { errs = append(errs, fmt.Errorf("cannot list pending test intake: %w", err)) }
	for _, req := range pending {
		if _, served := i.d.ChannelProducts[req.ChannelID]; !served { continue }
		if req.ReplyThreadTS != "" {
			m := domain.TakenMessage{ChannelID: req.ChannelID, TS: req.RequestTS, ThreadTS: req.ReplyThreadTS}
			if !seen[m] {
				seen[m] = true
				messages = append(messages, m)
			}
			threads[domain.TakenMessage{ChannelID: req.ChannelID, TS: req.ReplyThreadTS}] = true
		} else {
			threads[domain.TakenMessage{ChannelID: req.ChannelID, TS: req.RequestTS}] = true
		}
	}
	sort.SliceStable(messages, func(a, b int) bool { return messages[a].TS < messages[b].TS })
	blocked := map[domain.TakenMessage]bool{}
	for _, m := range messages {
		thread := domain.TakenMessage{ChannelID: m.ChannelID, TS: m.ThreadTS}
		if blocked[thread] { continue }
		itemCtx, cancel := context.WithTimeout(ctx, recoveryItemTimeout)
		err := i.recoverTestMessage(itemCtx, m)
		cancel()
		if err != nil {
			blocked[thread] = true
			errs = append(errs, fmt.Errorf("cannot recover test message %s/%s: %w", m.ChannelID, m.TS, err))
		}
	}
	for thread := range threads {
		if blocked[thread] { continue }
		itemCtx, cancel := context.WithTimeout(ctx, recoveryItemTimeout)
		i.testMu.Lock()
		current, err := i.d.Requests.Find(itemCtx, thread.ChannelID, thread.TS)
		if err == nil {
			err = i.fix(itemCtx, controllerslack.Message{ChannelID: thread.ChannelID, ThreadTS: thread.TS}, i.d.ChannelProducts[thread.ChannelID], current)
		}
		i.testMu.Unlock()
		cancel()
		if err != nil { errs = append(errs, fmt.Errorf("cannot resume queued fix %s/%s: %w", thread.ChannelID, thread.TS, err)) }
	}
	return errors.Join(errs...)
}

func (i *Intake) recoverTestMessage(ctx context.Context, m domain.TakenMessage) error {
	receipt, err := i.d.Requests.Find(ctx, m.ChannelID, m.TS)
	if err == nil && receipt.ReplyThreadTS != "" && receipt.State == domain.IntakeAnswered {
		i.forget(ctx, controllerslack.Message{ChannelID: m.ChannelID, TS: m.TS, ThreadTS: m.ThreadTS})
		return nil
	}
	if errors.Is(err, domain.ErrNotFound) || (err == nil && receipt.ReplyAnswer == "") {
		return i.recoverMessage(ctx, m)
	}
	if err != nil { return fmt.Errorf("cannot read test message receipt: %w", err) }
	i.testMu.Lock()
	defer i.testMu.Unlock()
	receipt, err = i.d.Requests.TestReply(ctx, receipt.ReplyID)
	if err != nil { return fmt.Errorf("cannot recheck test result: %w", err) }
	reply := controllerslack.Message{ChannelID: m.ChannelID, TS: m.TS, ThreadTS: m.ThreadTS}
	if receipt.State != domain.IntakeAnswered {
		if err := i.deliverTestResult(ctx, reply, receipt); err != nil { return err }
	}
	i.closeReply(ctx, receipt.ReplyID)
	i.forget(ctx, reply)
	return nil
}

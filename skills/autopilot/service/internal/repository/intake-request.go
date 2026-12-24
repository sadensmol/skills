package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type IntakeRequest struct {
	db *sql.DB
}

func NewIntakeRequest(db *sql.DB) *IntakeRequest {
	return &IntakeRequest{db: db}
}

// Claim records the message when it is new and returns its row either way.
func (r *IntakeRequest) Claim(ctx context.Context, channelID, requestTS string, now time.Time) (domain.IntakeRequest, error) {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO intake_request (channel_id, request_ts, state, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (channel_id, request_ts) DO NOTHING`,
		channelID, requestTS, domain.IntakeClaimed, formatTime(now), formatTime(now))
	if err != nil {
		return domain.IntakeRequest{}, fmt.Errorf("cannot claim request %s in %s: %w", requestTS, channelID, err)
	}
	return r.Find(ctx, channelID, requestTS)
}

// ClaimTest records a test command of repo when the message is new and returns its row either way.
func (r *IntakeRequest) ClaimTest(ctx context.Context, channelID, requestTS, repo string, now time.Time) (domain.IntakeRequest, error) {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO intake_request (channel_id, request_ts, state, test_repo, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (channel_id, request_ts) DO NOTHING`,
		channelID, requestTS, domain.IntakeClaimed, repo, formatTime(now), formatTime(now))
	if err != nil {
		return domain.IntakeRequest{}, fmt.Errorf("cannot claim request %s in %s: %w", requestTS, channelID, err)
	}
	return r.Find(ctx, channelID, requestTS)
}

// SetTestRepo makes the message a test command of repo.
func (r *IntakeRequest) SetTestRepo(ctx context.Context, channelID, requestTS, repo string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE intake_request SET test_repo = ?, updated_at = ? WHERE channel_id = ? AND request_ts = ?`,
		repo, formatTime(now), channelID, requestTS)
	if err != nil {
		return fmt.Errorf("cannot set the test repo of request %s in %s: %w", requestTS, channelID, err)
	}
	return requireAffected(result, fmt.Sprintf("request %s in %s", requestTS, channelID))
}

// Find returns the row of a message, or domain.ErrNotFound when intake never took it.
func (r *IntakeRequest) Find(ctx context.Context, channelID, requestTS string) (domain.IntakeRequest, error) {
	req := domain.IntakeRequest{ChannelID: channelID, RequestTS: requestTS}
	err := r.db.QueryRowContext(ctx, `
SELECT state, issue_id, issue_key, issue_title, issue_url, test_repo, reply_thread_ts, reply_id, reply_acknowledged, reply_answer, reply_card_ts, reply_card_text, fix_requested
FROM intake_request WHERE channel_id = ? AND request_ts = ?`,
		channelID, requestTS).Scan(&req.State, &req.Issue.ID, &req.Issue.Key, &req.Issue.Title, &req.Issue.URL, &req.TestRepo,
		&req.ReplyThreadTS, &req.ReplyID, &req.ReplyAcknowledged, &req.ReplyAnswer, &req.ReplyCardTS, &req.ReplyCardText, &req.FixRequested)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.IntakeRequest{}, fmt.Errorf("request %s in %s: %w", requestTS, channelID, domain.ErrNotFound)
	}
	if err != nil {
		return domain.IntakeRequest{}, fmt.Errorf("cannot read request %s in %s: %w", requestTS, channelID, err)
	}
	return req, nil
}

// Deciding returns the messages that wait for the control room's decision and were taken in since the time given.
func (r *IntakeRequest) Deciding(ctx context.Context, since time.Time) ([]domain.IntakeRequest, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT channel_id, request_ts FROM intake_request WHERE state = ? AND test_repo = '' AND reply_thread_ts = '' AND updated_at >= ? ORDER BY created_at`,
		domain.IntakeDeciding, formatTime(since))
	if err != nil {
		return nil, fmt.Errorf("cannot list the requests that wait for a decision: %w", err)
	}
	defer rows.Close()
	var out []domain.IntakeRequest
	for rows.Next() {
		req := domain.IntakeRequest{State: domain.IntakeDeciding}
		if err := rows.Scan(&req.ChannelID, &req.RequestTS); err != nil {
			return nil, fmt.Errorf("cannot read a request that waits for a decision: %w", err)
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

func (r *IntakeRequest) ClaimTestReply(ctx context.Context, m domain.TakenMessage, now time.Time) (domain.IntakeRequest, error) {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO intake_request (channel_id, request_ts, state, reply_thread_ts, reply_id, created_at, updated_at)
SELECT ?, ?, ?, ?, MAX(COALESCE(MAX(reply_id), 0) + 1, ?), ?, ? FROM intake_request WHERE 1
ON CONFLICT (channel_id, request_ts) DO NOTHING`,
		m.ChannelID, m.TS, domain.IntakeClaimed, m.ThreadTS, now.UnixMilli(), formatTime(now), formatTime(now))
	if err != nil { return domain.IntakeRequest{}, fmt.Errorf("cannot claim test reply %s: %w", m.TS, err) }
	return r.Find(ctx, m.ChannelID, m.TS)
}

func (r *IntakeRequest) TestReply(ctx context.Context, id int64) (domain.IntakeRequest, error) {
	var channelID, ts string
	err := r.db.QueryRowContext(ctx, `SELECT channel_id, request_ts FROM intake_request WHERE reply_id = ? AND reply_thread_ts <> ''`, id).Scan(&channelID, &ts)
	if errors.Is(err, sql.ErrNoRows) { return domain.IntakeRequest{}, fmt.Errorf("test reply %d: %w", id, domain.ErrNotFound) }
	if err != nil { return domain.IntakeRequest{}, fmt.Errorf("cannot find test reply %d: %w", id, err) }
	return r.Find(ctx, channelID, ts)
}

func (r *IntakeRequest) SetTestReplyDelivery(ctx context.Context, req domain.IntakeRequest, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE intake_request SET reply_acknowledged = ?, reply_answer = ?, reply_card_ts = ?, reply_card_text = ?, updated_at = ? WHERE channel_id = ? AND request_ts = ?`,
		req.ReplyAcknowledged, req.ReplyAnswer, req.ReplyCardTS, req.ReplyCardText, formatTime(now), req.ChannelID, req.RequestTS)
	if err != nil { return fmt.Errorf("cannot save delivery of test reply %s: %w", req.RequestTS, err) }
	return nil
}

func (r *IntakeRequest) TestByIssue(ctx context.Context, key domain.IssueKey) (domain.IntakeRequest, error) {
	var channelID, ts string
	err := r.db.QueryRowContext(ctx, `SELECT channel_id, request_ts FROM intake_request
WHERE issue_key = ? AND test_repo <> '' AND reply_thread_ts = '' ORDER BY created_at, channel_id, request_ts LIMIT 1`, key).Scan(&channelID, &ts)
	if errors.Is(err, sql.ErrNoRows) { return domain.IntakeRequest{}, fmt.Errorf("test of issue %s: %w", key, domain.ErrNotFound) }
	if err != nil { return domain.IntakeRequest{}, fmt.Errorf("cannot find test of issue %s: %w", key, err) }
	return r.Find(ctx, channelID, ts)
}

func (r *IntakeRequest) SetFixRequested(ctx context.Context, req domain.IntakeRequest, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE intake_request SET fix_requested = ?, updated_at = ? WHERE channel_id = ? AND request_ts = ?`,
		req.FixRequested, formatTime(now), req.ChannelID, req.RequestTS)
	if err != nil { return fmt.Errorf("cannot save fix authorization of %s: %w", req.RequestTS, err) }
	return nil
}

func (r *IntakeRequest) PendingTestIntake(ctx context.Context) ([]domain.IntakeRequest, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT channel_id, request_ts FROM intake_request
WHERE (reply_thread_ts <> '' AND state <> 'answered') OR (fix_requested <> 0 AND test_repo <> '')
ORDER BY created_at, request_ts, channel_id`)
	if err != nil { return nil, fmt.Errorf("cannot list pending test intake: %w", err) }
	var keys []domain.TakenMessage
	for rows.Next() {
		var k domain.TakenMessage
		if err := rows.Scan(&k.ChannelID, &k.TS); err != nil { rows.Close(); return nil, fmt.Errorf("cannot read pending test intake: %w", err) }
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil { rows.Close(); return nil, fmt.Errorf("cannot scan pending test intake: %w", err) }
	if err := rows.Close(); err != nil { return nil, fmt.Errorf("cannot close pending test intake: %w", err) }
	var out []domain.IntakeRequest
	for _, k := range keys {
		req, err := r.Find(ctx, k.ChannelID, k.TS)
		if err != nil { return nil, fmt.Errorf("cannot read pending test intake: %w", err) }
		out = append(out, req)
	}
	return out, nil
}

func (r *IntakeRequest) TestBugCards(ctx context.Context, channelID, threadTS, issueKey string) ([]domain.IntakeRequest, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT request_ts, reply_card_ts, reply_card_text FROM intake_request
WHERE channel_id = ? AND reply_thread_ts = ? AND issue_key = ? AND reply_card_ts <> '' ORDER BY request_ts`, channelID, threadTS, issueKey)
	if err != nil { return nil, fmt.Errorf("cannot list test bug cards: %w", err) }
	defer rows.Close()
	var out []domain.IntakeRequest
	for rows.Next() {
		req := domain.IntakeRequest{ChannelID: channelID}
		if err := rows.Scan(&req.RequestTS, &req.ReplyCardTS, &req.ReplyCardText); err != nil { return nil, fmt.Errorf("cannot read test bug card: %w", err) }
		out = append(out, req)
	}
	return out, rows.Err()
}

// SetIssue records the created issue and moves the row to IntakeIssued.
func (r *IntakeRequest) SetIssue(ctx context.Context, channelID, requestTS string, issue domain.IntakeIssue, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `
UPDATE intake_request SET state = ?, issue_id = ?, issue_key = ?, issue_title = ?, issue_url = ?, updated_at = ?
WHERE channel_id = ? AND request_ts = ?`,
		domain.IntakeIssued, issue.ID, issue.Key, issue.Title, issue.URL, formatTime(now), channelID, requestTS)
	if err != nil {
		return fmt.Errorf("cannot record issue of request %s in %s: %w", requestTS, channelID, err)
	}
	return requireAffected(result, fmt.Sprintf("request %s in %s", requestTS, channelID))
}

func (r *IntakeRequest) SetState(ctx context.Context, channelID, requestTS string, state domain.IntakeState, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE intake_request SET state = ?, updated_at = ? WHERE channel_id = ? AND request_ts = ?`,
		state, formatTime(now), channelID, requestTS)
	if err != nil {
		return fmt.Errorf("cannot set state of request %s in %s: %w", requestTS, channelID, err)
	}
	return requireAffected(result, fmt.Sprintf("request %s in %s", requestTS, channelID))
}

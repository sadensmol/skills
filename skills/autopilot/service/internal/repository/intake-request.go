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
SELECT state, issue_id, issue_key, issue_title, issue_url, test_repo FROM intake_request WHERE channel_id = ? AND request_ts = ?`,
		channelID, requestTS).Scan(&req.State, &req.Issue.ID, &req.Issue.Key, &req.Issue.Title, &req.Issue.URL, &req.TestRepo)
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
SELECT channel_id, request_ts FROM intake_request WHERE state = ? AND test_repo = '' AND updated_at >= ? ORDER BY created_at`,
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

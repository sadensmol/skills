package usecase

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

func (i *Intake) RetryFailedTest(ctx context.Context, originalTS, name string) error {
	if ok, err := regexp.MatchString(`^\d{10}\.\d{6}$`, originalTS); err != nil || !ok {
		return errors.New("retry requires the actual original owner-message timestamp")
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
	var channel string
	var repo config.Repo
	for id, project := range i.d.ChannelProducts {
		r, served := project.Repo(name)
		if !served || !r.Test.Enabled() { continue }
		auth, err := i.d.Requests.Find(ctx, id, originalTS)
		if errors.Is(err, domain.ErrNotFound) { continue }
		if err != nil { return fmt.Errorf("cannot load the original test authorization: %w", err) }
		if auth.ChannelID != id || auth.RequestTS != originalTS || auth.State != domain.IntakeTesting || auth.TestRepo != name || auth.Issue.Key != "" || auth.FixRequested != domain.FixNone {
			continue
		}
		if channel != "" { return errors.New("original owner-test source is ambiguous") }
		channel, repo = id, r
	}
	if channel == "" { return errors.New("no original owner-test authorization matches this message and repo") }
	if i.d.Runs == nil { return errors.New("cannot verify the original thread has no conflicting work") }
	if _, err := i.d.Runs.FindByRequest(ctx, channel, originalTS); err == nil {
		return errors.New("the original test thread already owns a work run; retry cannot reopen or replace it")
	} else if !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("cannot check conflicting work in the original test thread: %w", err)
	}
	retries, ok := i.d.Tests.(interface { RetryMain(context.Context, MainTest) (bool, error) })
	if !ok { return errors.New("durable owner-test retry lifecycle is unavailable") }
	started, err := retries.RetryMain(ctx, MainTest{ChannelID: channel, ThreadTS: originalTS, Repo: repo})
	if err != nil { return fmt.Errorf("cannot retry the original failed owner test: %w", err) }
	if !started { return errors.New("the original failed owner test did not start") }
	return nil
}

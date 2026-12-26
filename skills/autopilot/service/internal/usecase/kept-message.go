package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
)

// keptWindow is how old an unhandled message may be for a restart to take it in again.
const keptWindow = 24 * time.Hour

// Keep records an owner message before any slow step, so a service that stops or crashes meanwhile takes it in again.
func (i *Intake) Keep(ctx context.Context, m controllerslack.Message) error {
	_, err := i.d.Requests.Keep(ctx, domain.TakenMessage{ChannelID: m.ChannelID, TS: m.TS, ThreadTS: m.ThreadTS}, i.d.Now())
	return err
}

// keeping handles a message between its record and the end of it. A message that the control room has open keeps its
// record until it is decided; a service that stops keeps it too.
func (i *Intake) keeping(ctx context.Context, m controllerslack.Message, handle func() error) error {
	i.handling.Add(1)
	defer i.handling.Add(-1)
	fresh, err := i.d.Requests.Keep(ctx, domain.TakenMessage{ChannelID: m.ChannelID, TS: m.TS, ThreadTS: m.ThreadTS}, i.d.Now())
	// a WhatsApp webhook keeps its message before it answers Meta, and stores it once, so this handling owns the record
	fresh = fresh || !fromSlack(m)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("message %s in %s is not safe from a restart", m.TS, m.ChannelID)
	}
	err = handle()
	if err == nil && fresh && !i.isOpen(m) {
		i.forget(ctx, m)
	}
	return err
}

// forget drops the record of a handled message; a context that ended means that the service stops, so it stays.
func (i *Intake) forget(ctx context.Context, m controllerslack.Message) {
	if ctx.Err() != nil {
		return
	}
	if err := i.d.Requests.Forget(ctx, m.ChannelID, m.TS); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("message %s in %s comes again after a restart", m.TS, m.ChannelID)
	}
}

// isOpen reports whether the control room still has to decide the message.
func (i *Intake) isOpen(m controllerslack.Message) bool {
	i.testMu.Lock()
	for _, open := range i.openReplies {
		if open.msg.ChannelID == m.ChannelID && open.msg.TS == m.TS {
			i.testMu.Unlock()
			return true
		}
	}
	i.testMu.Unlock()
	i.requestMu.Lock()
	defer i.requestMu.Unlock()
	for _, open := range i.openRequests {
		if handed := open.handed(); handed.ChannelID == m.ChannelID && handed.TS == m.TS {
			return true
		}
	}
	return false
}

// handed is the message of the open request that the control room has.
func (r openRequest) handed() controllerslack.Message {
	if r.reply.TS != "" {
		return r.reply
	}
	return r.request
}

// recoverKept takes in again the messages that the last service left unhandled. A top-level message that waits for
// the control room is not one of them: its request row brings it back.
func (i *Intake) recoverKept(ctx context.Context) error {
	kept, err := i.d.Requests.Kept(ctx, i.d.Now().Add(-keptWindow))
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range kept {
		if _, ok := i.d.ChannelProducts[k.ChannelID]; !ok {
			continue
		}
		itemCtx, cancel := context.WithTimeout(ctx, recoveryItemTimeout)
		err := i.recoverKeptMessage(itemCtx, k)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot take in message %s of %s again: %w", k.TS, k.ChannelID, err))
		}
	}
	return errors.Join(errs...)
}

func (i *Intake) recoverKeptMessage(ctx context.Context, k domain.TakenMessage) error {
	if k.ThreadTS != "" {
		parent, err := i.d.Requests.Find(ctx, k.ChannelID, k.ThreadTS)
		if err != nil && !errors.Is(err, domain.ErrNotFound) { return fmt.Errorf("cannot read kept message thread: %w", err) }
		if err == nil && parent.TestRepo != "" { return nil }
	}
	return i.recoverMessage(ctx, k)
}

func (i *Intake) recoverMessage(ctx context.Context, k domain.TakenMessage) error {
	m := controllerslack.Message{ChannelID: k.ChannelID, TS: k.TS, ThreadTS: k.ThreadTS}
	if i.isOpen(m) {
		return nil
	}
	if k.ThreadTS == "" {
		req, err := i.d.Requests.Find(ctx, k.ChannelID, k.TS)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		if err == nil && req.State != domain.IntakeClaimed {
			i.forget(ctx, m)
			return nil
		}
		read, err := i.d.Slack.Message(ctx, k.ChannelID, k.TS)
		if err != nil {
			return err
		}
		m = readMessage(k.ChannelID, k.TS, read)
	} else {
		read, err := i.d.Slack.Reply(ctx, k.ChannelID, k.ThreadTS, k.TS)
		if err != nil {
			return err
		}
		m = readMessage(k.ChannelID, k.TS, read)
		m.ThreadTS = k.ThreadTS
	}
	log.Warn().Ctx(ctx).Msgf("message %s of %s was not handled before the restart: it is taken in again", k.TS, k.ChannelID)
	// the record exists, so its first handling owns it: drop it and let this one record it
	i.forget(ctx, m)
	if k.ThreadTS == "" {
		return i.NewRequest(ctx, m)
	}
	return i.ThreadReply(ctx, m)
}

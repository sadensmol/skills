package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"

	"github.com/rs/zerolog/log"
	"github.com/sadensmol/autopilot/internal/domain"
)

type IProcessControl interface {
	FreezeCandidates(ctx context.Context, dir string, otherRunDirs []string) ([]domain.ProcessStatus, error)
	InspectInstance(ctx context.Context, identity domain.ProcessIdentity) (domain.ProcessStatus, bool, error)
	SignalInstance(ctx context.Context, identity domain.ProcessIdentity, sig syscall.Signal) (bool, error)
}

type IOwnedProcessStopper interface {
	StopOwnedInstance(ctx context.Context, identity domain.ProcessIdentity, dir string, otherRunDirs []string) (bool, error)
}

type IStopJournal interface {
	RunsWithStops(ctx context.Context) ([]domain.IssueKey, error)
	LoadStops(ctx context.Context, key domain.IssueKey) ([]domain.ProcessIdentity, error)
	SaveStops(ctx context.Context, key domain.IssueKey, identities []domain.ProcessIdentity) error
}

type stopRecoveryMode uint8

const (
	retryRecordedStops stopRecoveryMode = iota
	repairUnexpectedStops
	releaseStops
)

func (w *ResourceWatch) RecoverStopped(ctx context.Context) error {
	return w.recoverStops(ctx, repairUnexpectedStops)
}

func (w *ResourceWatch) RepairStopped(ctx context.Context, key domain.IssueKey) (bool, error) {
	return w.checkStopped(ctx, key, repairUnexpectedStops)
}

func (w *ResourceWatch) recoverStops(ctx context.Context, mode stopRecoveryMode) error {
	if w.d.StopJournal == nil {
		return nil
	}
	keys, first := w.d.StopJournal.RunsWithStops(ctx)
	if mode == repairUnexpectedStops {
		active, err := w.d.Runs.ListActive(ctx)
		recordStopError(ctx, &first, err)
		for _, run := range active {
			if !slices.Contains(keys, run.IssueKey) {
				keys = append(keys, run.IssueKey)
			}
		}
	}
	for _, key := range keys {
		_, err := w.checkStopped(ctx, key, mode)
		recordStopError(ctx, &first, err)
	}
	return first
}

func (w *ResourceWatch) checkStopped(ctx context.Context, key domain.IssueKey, mode stopRecoveryMode) (bool, error) {
	if w.d.StopJournal == nil && w.d.ProcessControl == nil {
		return false, nil
	}
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if errors.Is(err, domain.ErrNotFound) {
		run = domain.Run{IssueKey: key}
	} else if err != nil {
		return false, fmt.Errorf("cannot check freeze of %s: %w", key, err)
	}
	w.stops.Lock()
	defer w.stops.Unlock()
	return w.reconcileStops(ctx, run, mode)
}

func (w *ResourceWatch) reconcileStops(ctx context.Context, run domain.Run, mode stopRecoveryMode) (bool, error) {
	if w.d.StopJournal == nil || w.d.ProcessControl == nil {
		return false, errors.New("stop recovery requires both a journal and process control")
	}
	key := run.IssueKey
	recorded, err := w.d.StopJournal.LoadStops(ctx, key)
	var first error
	if err != nil {
		first = fmt.Errorf("cannot load recorded stops of %s: %w", key, err)
		if mode != repairUnexpectedStops {
			return false, first
		}
		recorded = nil
	}
	frozen := run.EndedAt.IsZero() && run.Pause.Frozen() && mode != releaseStops
	scanLegacy := !frozen && run.WorktreeBase != "" &&
		(mode == repairUnexpectedStops && run.EndedAt.IsZero() ||
			mode == releaseStops && run.Pause.Frozen() && len(recorded) == 0 && len(run.PausedPIDs) > 0)
	if len(recorded) == 0 && !scanLegacy {
		return false, first
	}
	otherFrozen, err := w.otherFrozenStops(ctx, key)
	if err != nil {
		recordStopError(ctx, &first, err)
		return false, first
	}
	keep := make([]domain.ProcessIdentity, 0, len(recorded))
	known := make(map[int]bool, len(recorded))
	repaired := false
	for _, id := range recorded {
		known[id.PID] = true
		p, same, err := w.d.ProcessControl.InspectInstance(ctx, id)
		if err != nil {
			keep = append(keep, id)
			recordStopError(ctx, &first, fmt.Errorf("cannot verify recorded stop of run %s: %w", key, err))
			continue
		}
		if !same {
			continue
		}
		if frozen && slices.Contains(run.PausedPIDs, id.PID) || otherFrozen.covered[id] {
			keep = append(keep, id)
			continue
		}
		if err := otherFrozen.unresolvedLegacy[id.PID]; err != nil {
			keep = append(keep, id)
			recordStopError(ctx, &first, err)
			continue
		}
		if p.State == 't' {
			keep = append(keep, id)
			recordStopError(ctx, &first, fmt.Errorf("recorded process %d of run %s is traced", id.PID, key))
			continue
		}
		// a thread can consume STOP before the leader enters T. CONT cancels an in-flight group stop.
		sent, err := w.continueStopped(ctx, key, id)
		if err != nil {
			keep = append(keep, id)
			recordStopError(ctx, &first, err)
		}
		repaired = repaired || sent && (p.State == 'T' || p.StopPending)
	}
	if len(keep) != len(recorded) {
		recordStopError(ctx, &first, w.d.StopJournal.SaveStops(ctx, key, keep))
	}
	if !scanLegacy {
		return repaired, first
	}
	candidates, err := w.freezeCandidates(ctx, run)
	if err != nil {
		recordStopError(ctx, &first, err)
		return repaired, first
	}
	for _, p := range candidates {
		if p.State != 'T' || known[p.Identity.PID] || otherFrozen.covered[p.Identity] {
			continue
		}
		if err := otherFrozen.unresolvedLegacy[p.Identity.PID]; err != nil {
			recordStopError(ctx, &first, err)
			continue
		}
		sent, err := w.continueStopped(ctx, key, p.Identity)
		recordStopError(ctx, &first, err)
		repaired = repaired || sent
	}
	return repaired, first
}

func (w *ResourceWatch) continueStopped(ctx context.Context, key domain.IssueKey, id domain.ProcessIdentity) (bool, error) {
	sent, err := w.d.ProcessControl.SignalInstance(ctx, id, syscall.SIGCONT)
	if err != nil {
		return false, fmt.Errorf("cannot repair stopped process %d of run %s: %w", id.PID, key, err)
	}
	if sent {
		log.Warn().Ctx(ctx).Msgf("sent SIGCONT to clear a stop of process %d in run %s", id.PID, key)
	}
	return sent, nil
}

func recordStopError(ctx context.Context, first *error, err error) {
	if err == nil {
		return
	}
	if *first == nil {
		*first = err
		return
	}
	log.Warn().Ctx(ctx).Err(err).Msg("another stop recovery operation failed")
}

type frozenStopCoverage struct {
	covered          map[domain.ProcessIdentity]bool
	unresolvedLegacy map[int]error
}

func (w *ResourceWatch) otherFrozenStops(ctx context.Context, key domain.IssueKey) (frozenStopCoverage, error) {
	paused, err := w.d.Runs.ListPaused(ctx)
	if err != nil {
		return frozenStopCoverage{}, fmt.Errorf("cannot check other current freezes: %w", err)
	}
	coverage := frozenStopCoverage{
		covered:          map[domain.ProcessIdentity]bool{},
		unresolvedLegacy: map[int]error{},
	}
	for _, run := range paused {
		if run.IssueKey == key || !run.EndedAt.IsZero() || !run.Pause.Frozen() || len(run.PausedPIDs) == 0 {
			continue
		}
		recorded, err := w.d.StopJournal.LoadStops(ctx, run.IssueKey)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot verify freeze membership of %s", run.IssueKey)
		}
		legacyPIDs := make(map[int]bool, len(run.PausedPIDs))
		for _, pid := range run.PausedPIDs {
			legacyPIDs[pid] = true
		}
		for _, id := range recorded {
			if slices.Contains(run.PausedPIDs, id.PID) {
				coverage.covered[id] = true
				delete(legacyPIDs, id.PID)
			}
		}
		if len(legacyPIDs) == 0 {
			continue
		}
		candidates, err := w.freezeCandidates(ctx, run)
		if err != nil {
			for pid := range legacyPIDs {
				coverage.unresolvedLegacy[pid] = fmt.Errorf("cannot verify legacy freeze ownership of process %d in run %s: %w", pid, run.IssueKey, err)
			}
			continue
		}
		for _, p := range candidates {
			if p.Identity.Valid() && legacyPIDs[p.Identity.PID] {
				coverage.covered[p.Identity] = true
			}
		}
	}
	return coverage, nil
}

func (w *ResourceWatch) freezeCandidates(ctx context.Context, run domain.Run) ([]domain.ProcessStatus, error) {
	if run.WorktreeBase == "" {
		return nil, nil
	}
	otherDirs, err := w.otherRunDirs(ctx, run.IssueKey)
	if err != nil {
		return nil, err
	}
	candidates, err := w.d.ProcessControl.FreezeCandidates(ctx, run.WorktreeBase, otherDirs)
	if err != nil {
		return nil, fmt.Errorf("cannot discover execution of run %s: %w", run.IssueKey, err)
	}
	return candidates, nil
}

func (w *ResourceWatch) otherRunDirs(ctx context.Context, key domain.IssueKey) ([]string, error) {
	active, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot check other run worktrees: %w", err)
	}
	var otherDirs []string
	for _, other := range active {
		if other.IssueKey != key && other.WorktreeBase != "" {
			otherDirs = append(otherDirs, other.WorktreeBase)
		}
	}
	return otherDirs, nil
}

func (w *ResourceWatch) stopOwnedInstance(ctx context.Context, run domain.Run, id domain.ProcessIdentity) (bool, error) {
	otherDirs, err := w.otherRunDirs(ctx, run.IssueKey)
	if err != nil {
		return false, err
	}
	if stopper, ok := w.d.ProcessControl.(IOwnedProcessStopper); ok {
		return stopper.StopOwnedInstance(ctx, id, run.WorktreeBase, otherDirs)
	}
	// older injected controls implement selection and signaling separately.
	candidates, err := w.d.ProcessControl.FreezeCandidates(ctx, run.WorktreeBase, otherDirs)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(candidates, func(p domain.ProcessStatus) bool {
		return p.Identity == id && p.State != 'T' && p.State != 't' && !p.StopPending
	}) {
		return false, nil
	}
	return w.d.ProcessControl.SignalInstance(ctx, id, syscall.SIGSTOP)
}

func (w *ResourceWatch) freezeExecution(ctx context.Context, run domain.Run, pause domain.Pause) (int, error) {
	w.stops.Lock()
	defer w.stops.Unlock()
	if _, err := w.reconcileStops(ctx, run, retryRecordedStops); err != nil {
		return 0, err
	}
	remaining, err := w.d.StopJournal.LoadStops(ctx, run.IssueKey)
	if err != nil {
		return 0, err
	}
	if len(remaining) != 0 {
		return 0, fmt.Errorf("cannot freeze %s while prior stop intents remain", run.IssueKey)
	}
	otherFrozen, err := w.otherFrozenStops(ctx, run.IssueKey)
	if err != nil {
		return 0, err
	}
	var identities []domain.ProcessIdentity
	var pids []int
	for pass := range 2 {
		candidates, err := w.freezeCandidates(ctx, run)
		if err != nil {
			return 0, err
		}
		fresh := slices.DeleteFunc(candidates, func(p domain.ProcessStatus) bool {
			return !p.Identity.Valid() || p.State == 'T' || p.State == 't' || p.StopPending ||
				otherFrozen.covered[p.Identity] || slices.Contains(pids, p.Identity.PID)
		})
		if pass > 0 && len(fresh) == 0 {
			break
		}
		for _, p := range fresh {
			identities = append(identities, p.Identity)
			pids = append(pids, p.Identity.PID)
		}
		if len(fresh) > 0 {
			if err := w.d.StopJournal.SaveStops(ctx, run.IssueKey, identities); err != nil {
				return 0, fmt.Errorf("cannot record stop intents of %s: %w", run.IssueKey, err)
			}
		}
		if err := w.d.Runs.SetPause(ctx, run.IssueKey, pause, pids, w.d.Now()); err != nil {
			return 0, fmt.Errorf("cannot publish freeze of %s: %w", run.IssueKey, err)
		}
		for _, p := range fresh {
			sent, err := w.stopOwnedInstance(ctx, run, p.Identity)
			if err != nil {
				return 0, fmt.Errorf("cannot stop process %d of run %s: %w", p.Identity.PID, run.IssueKey, err)
			}
			if !sent {
				identities = slices.DeleteFunc(identities, func(id domain.ProcessIdentity) bool { return id == p.Identity })
				pids = slices.DeleteFunc(pids, func(pid int) bool { return pid == p.Identity.PID })
				if err := w.d.Runs.SetPause(ctx, run.IssueKey, pause, pids, w.d.Now()); err != nil {
					return 0, fmt.Errorf("cannot update freeze membership of %s: %w", run.IssueKey, err)
				}
				if err := w.d.StopJournal.SaveStops(ctx, run.IssueKey, identities); err != nil {
					return 0, fmt.Errorf("cannot update stop intents of %s: %w", run.IssueKey, err)
				}
			}
		}
	}
	return len(identities), nil
}

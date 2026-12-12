package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
)

type PostDeployData struct {
	Dir string
	Registry config.Registry
	Control IControlRoom
	Now func() time.Time
}

type PostDeploy struct {
	d PostDeployData
	store *repository.PostDeploy
	mu sync.Mutex
}

func NewPostDeploy(d PostDeployData) *PostDeploy {
	return &PostDeploy{d: d, store: repository.NewPostDeploy(d.Dir)}
}

func (p *PostDeploy) Plan(run domain.Run, repo domain.RunRepo) (domain.PostDeploy, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	project, err := runProject(p.d.Registry, run)
	if err != nil { return domain.PostDeploy{}, err }
	configured, ok := project.Repo(repo.Repo)
	if !ok { return domain.PostDeploy{}, errors.New("post-deploy repo is outside the run's project") }
	if configured.PostDeploy.Handoff == "" { return domain.PostDeploy{}, nil }
	if configured.Deploy.Manual != "" || repo.Merge.SHA == "" || repo.Watch.State != prMerged {
		return domain.PostDeploy{}, errors.New("post-deploy handoff requires a merged PR and an automatic deploy")
	}
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s", run.IssueKey, repo.Repo, repo.PRURL, repo.Merge.SHA))))
	existing, err := p.store.Read(id)
	if err == nil { return existing, nil }
	if !errors.Is(err, domain.ErrNotFound) { return domain.PostDeploy{}, err }
	event := domain.PostDeploy{
		ID: id, IssueKey: run.IssueKey, Project: run.Product, Repo: repo.Repo, Handoff: configured.PostDeploy.Handoff,
		PRURL: repo.PRURL, MergeSHA: repo.Merge.SHA, ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, RunBase: run.WorktreeBase,
	}
	if err := p.store.Save(event); err != nil { return domain.PostDeploy{}, err }
	return event, nil
}

func (p *PostDeploy) Confirm(run domain.Run, repo domain.RunRepo, deployedSHA string) error {
	event, err := p.Plan(run, repo)
	if err != nil || event.ID == "" { return err }
	if deployedSHA == "" { return errors.New("post-deploy handoff needs the verified deployed SHA") }
	p.mu.Lock()
	defer p.mu.Unlock()
	event, err = p.store.Read(event.ID)
	if err != nil { return err }
	if event.Ready { return nil }
	event.Ready, event.DeployedSHA = true, deployedSHA
	return p.store.Save(event)
}

func (p *PostDeploy) List() ([]domain.PostDeploy, error) { return p.store.List() }

func (p *PostDeploy) Done(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	event, err := p.store.Read(id)
	if err != nil { return err }
	if !event.Ready || event.DeployedSHA == "" { return errors.New("post-deploy handoff cannot finish before deployment is confirmed") }
	event.Acknowledged = true
	return p.store.Save(event)
}

func (p *PostDeploy) Pump(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	events, err := p.store.List()
	if err != nil { return err }
	for _, event := range events {
		if !event.Ready || event.Acknowledged || !event.LastQueuedAt.IsZero() && p.d.Now().Sub(event.LastQueuedAt) < 5*time.Minute { continue }
		if p.d.Control == nil { return errors.New("the control room is unavailable; the post-deploy handoff remains durable") }
		line := fmt.Sprintf("autopilot post-deploy %s: %s after confirmed deploy of %s in run %s at %s; project %s; record %s/%s.json; check acknowledgement before work; after delivery run autopilot post-deploy-done %s",
			event.ID, event.Handoff, event.Repo, event.IssueKey, event.DeployedSHA, event.Project, p.d.Dir, event.ID, event.ID)
		if err := p.d.Control.Send(ctx, event.Project, line); err != nil { return fmt.Errorf("cannot queue the durable post-deploy handoff: %w", err) }
		event.LastQueuedAt = p.d.Now()
		if err := p.store.Save(event); err != nil { return err }
	}
	return nil
}

func (p *PostDeploy) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if err := p.Pump(ctx); err != nil && ctx.Err() == nil { log.Warn().Ctx(ctx).Err(err).Msg("post-deploy handoff remains in the durable outbox") }
		select {
		case <-ctx.Done(): return
		case <-ticker.C:
		}
	}
}

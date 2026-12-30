package repository

import (
	"context"

	"github.com/sadensmol/autopilot/internal/domain"
)

type StopJournal struct{}

func NewStopJournal(string) *StopJournal {
	return &StopJournal{}
}

func (j *StopJournal) RunsWithStops(context.Context) ([]domain.IssueKey, error) {
	return []domain.IssueKey{}, nil
}

func (j *StopJournal) LoadStops(context.Context, domain.IssueKey) ([]domain.ProcessIdentity, error) {
	return []domain.ProcessIdentity{}, nil
}

func (j *StopJournal) SaveStops(context.Context, domain.IssueKey, []domain.ProcessIdentity) error {
	return nil
}

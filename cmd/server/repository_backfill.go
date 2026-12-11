package server

import (
	"context"
	"time"

	"github.com/wnarutou/gitrieve/internal/ui"
)

func (s *Server) startRepositoryBackfill() {
	ctx, cancel := context.WithCancel(context.Background())
	s.repositoryBackfillCancel = cancel
	s.repositoryBackfillDone = make(chan struct{})
	go func() {
		defer close(s.repositoryBackfillDone)
		for {
			err := s.database.BackfillRepositoryProjection(ctx)
			if err == nil || ctx.Err() != nil {
				return
			}
			ui.Errorf("Repository summary backfill will retry in one minute; lists still use history: %s", err)
			retry := time.NewTimer(time.Minute)
			select {
			case <-ctx.Done():
				retry.Stop()
				return
			case <-retry.C:
			}
		}
	}()
}

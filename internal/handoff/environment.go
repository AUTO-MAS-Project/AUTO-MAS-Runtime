package handoff

import (
	"context"
	"errors"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
	"github.com/go-git/go-git/v5"
)

type component struct {
	active, candidate, previous, oldID, newID string
	repo                                      bool
}
type move struct {
	src, dst string
	identity *filesystem.DirectoryIdentity
}

func checkSourceHead(path, want string) error {
	r, err := git.PlainOpen(path)
	if err != nil {
		return err
	}
	head, err := r.Head()
	if err != nil {
		return err
	}
	if head.Hash().String() != want {
		return errors.New("source commit mismatch")
	}
	return nil
}

func (c component) check(ctx context.Context, l *config.Layout, path, want string, excluded map[string][]string) error {
	if c.repo {
		return gitrepo.VerifyTrackedCheckout(ctx, l, path, want)
	}
	got, err := uv.EnvironmentDigest(ctx, l, path, excluded)
	if errors.Is(err, uv.ErrVersionRevoked) {
		return fail("VERSION_REVOKED", false, err)
	}
	if err != nil {
		return err
	}
	if got != want || want == "" {
		return errors.New("environment digest mismatch")
	}
	return nil
}

// Plan every component before moving either member of a hot-update pair.
func (c component) plan(ctx context.Context, l *config.Layout, first, rollback bool, excluded map[string][]string, checkCandidate func(string) error) ([]move, error) {
	var moves []move
	active, err := filesystem.InspectManagedDirectory(ctx, l, c.active)
	if err != nil {
		return nil, err
	}
	cand, err := filesystem.InspectManagedDirectory(ctx, l, c.candidate)
	if err != nil {
		return nil, err
	}
	prev, err := filesystem.InspectManagedDirectory(ctx, l, c.previous)
	if err != nil {
		return nil, err
	}
	if rollback && first {
		if prev.Exists || active.Exists == cand.Exists {
			return nil, errors.New("ambiguous first run swap")
		}
		if active.Exists {
			return []move{{c.active, c.candidate, active.Identity}}, nil
		}
		return nil, nil
	}
	if rollback {
		if !prev.Exists {
			if !active.Exists || !cand.Exists {
				return nil, errors.New("rollback baseline missing")
			}
			return nil, c.check(ctx, l, c.active, c.oldID, excluded)
		}
		if err := c.check(ctx, l, c.previous, c.oldID, excluded); err != nil {
			return nil, err
		}
		if active.Exists {
			if cand.Exists {
				return nil, errors.New("ambiguous rollback target")
			}
			moves = append(moves, move{c.active, c.candidate, active.Identity})
		}
		return append(moves, move{c.previous, c.active, prev.Identity}), nil
	}
	if !cand.Exists {
		if !active.Exists || prev.Exists == first {
			return nil, errors.New("incomplete swap")
		}
		if prev.Exists {
			if err := c.check(ctx, l, c.previous, c.oldID, nil); err != nil {
				return nil, err
			}
		}
		return nil, checkCandidate(c.active)
	}
	if err := checkCandidate(c.candidate); err != nil {
		return nil, err
	}
	if active.Exists {
		if prev.Exists || first {
			return nil, errors.New("unexpected active or previous environment")
		}
		if err := c.check(ctx, l, c.active, c.oldID, nil); err != nil {
			return nil, err
		}
		moves = append(moves, move{c.active, c.previous, active.Identity})
	} else if prev.Exists {
		if first {
			return nil, errors.New("first run has a previous environment")
		}
		if err := c.check(ctx, l, c.previous, c.oldID, nil); err != nil {
			return nil, err
		}
	} else if !first {
		return nil, errors.New("baseline missing")
	}
	return append(moves, move{c.candidate, c.active, cand.Identity}), nil
}

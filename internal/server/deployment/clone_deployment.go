package deployment

import (
	"math/rand/v2"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Cloning is a deployment about to be copied (POST
// /api/v1/deployments/{id}/clone): Clone reads the original, Create writes
// the copy. The copy is a deployment of its own, made here beside Create so
// that every deployment the server makes comes from one of these two use
// cases.
type Cloning struct {
	s        *Service
	original *store.Deployment
}

// Clone reads the deployment to copy; store.ErrNotFound when there is none.
func (s *Service) Clone(id uint) (*Cloning, error) {
	original, err := s.d.Store.GetDeployment(id)
	if err != nil {
		return nil, err
	}
	return &Cloning{s: s, original: original}, nil
}

// Create writes the copy: active and awake, named "<name>-clone" and served
// under the original's served name with a fresh suffix, or named and served
// as name when it is not blank. Host access the original's container options
// state is judged again, as for a new deployment. The copy runs where the original may: its
// node requirements are rows of their own, which copying the row does not
// carry, so they are read and written with it.
func (c *Cloning) Create(name string) (*store.Deployment, error) {
	clone := *c.original
	clone.ID = 0
	clone.Name = c.original.Name + "-clone"
	clone.ServedName = withServedNameSuffix(c.original.ServedName)
	clone.State = store.DeployActive
	clone.DesiredSleep = 0
	clone.CreatedAt = time.Time{}
	clone.UpdatedAt = time.Time{}
	if name = strings.TrimSpace(name); name != "" {
		clone.Name = name
		clone.ServedName = name
	}
	if err := validateNames(clone.Name, clone.ServedName); err != nil {
		return nil, invalid(err)
	}
	// A clone is a new deployment: host access the original states is
	// judged by the security setting, not kept (ADR 0129 decision 6).
	if err := c.s.CheckClonedHostAccess(c.original); err != nil {
		return nil, err
	}
	reqs, err := c.s.d.Store.DeploymentRequirements(c.original.ID)
	if err != nil {
		return nil, CreateRowError(err)
	}
	created, err := c.s.d.Store.CreateDeploymentWithRequirements(&clone, reqs)
	if err != nil {
		return nil, CreateRowError(err)
	}
	return created, nil
}

const servedNameSuffixAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// withServedNameSuffix gives a name a random four-character suffix, the same
// shape the deploy form proposes, so a copy of a deployment does not ask for
// the served name its original holds.
func withServedNameSuffix(name string) string {
	suffix := make([]byte, 4)
	for i := range suffix {
		suffix[i] = servedNameSuffixAlphabet[rand.IntN(len(servedNameSuffixAlphabet))]
	}
	return name + "-" + string(suffix)
}

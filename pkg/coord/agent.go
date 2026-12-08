package coord

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	repopkg "github.com/odvcencio/graft/pkg/repo"
)

// AgentInfo describes a registered coordination agent.
type AgentInfo struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Workspace   string    `json:"workspace"`
	Host        string    `json:"host"`
	PID         int       `json:"pid"`
	StartedAt   time.Time `json:"started_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
}

func generateAgentID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// RegisterAgent creates a new agent entry in refs/coord/agents/{id}.
func (c *Coordinator) RegisterAgent(info AgentInfo) (string, error) {
	id, err := generateAgentID()
	if err != nil {
		return "", fmt.Errorf("generate agent ID: %w", err)
	}
	info.ID = id
	info.PID = os.Getpid()
	info.StartedAt = time.Now().UTC()
	info.HeartbeatAt = info.StartedAt

	h, err := c.writeJSONBlob(info)
	if err != nil {
		return "", err
	}

	ref := refPath("agents", id)
	if err := c.Repo.UpdateRef(ref, h); err != nil {
		return "", fmt.Errorf("write agent ref: %w", err)
	}

	c.AgentID = id
	_ = c.PublishToFeed("agent_joined", map[string]any{
		"workspace": info.Workspace,
		"mode":      "editing",
		"host":      info.Host,
	})
	return id, nil
}

// AgentStartedAt returns the StartedAt time for the current agent.
// Returns the zero value if no agent is registered.
func (c *Coordinator) AgentStartedAt() time.Time {
	if c.AgentID == "" {
		return time.Time{}
	}
	agent, err := c.GetAgent(c.AgentID)
	if err != nil {
		return time.Time{}
	}
	return agent.StartedAt
}

// GetAgent reads a single agent's info by ID.
func (c *Coordinator) GetAgent(id string) (*AgentInfo, error) {
	ref := refPath("agents", id)
	h, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return nil, fmt.Errorf("agent %s not found: %w", id, err)
	}
	var info AgentInfo
	if err := c.readJSONBlob(h, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ListAgents returns all registered agents.
func (c *Coordinator) ListAgents() ([]AgentInfo, error) {
	prefix := "coord/agents"
	refs, err := c.Repo.ListRefs(prefix)
	if err != nil {
		return nil, fmt.Errorf("list agent refs: %w", err)
	}

	var agents []AgentInfo
	for _, h := range refs {
		var info AgentInfo
		if err := c.readJSONBlob(h, &info); err != nil {
			continue // skip corrupt entries
		}
		agents = append(agents, info)
	}
	return agents, nil
}

// Heartbeat updates the agent's heartbeat timestamp.
func (c *Coordinator) Heartbeat(id string) error {
	ref := refPath("agents", id)
	oldHash, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return fmt.Errorf("agent %s not found: %w", id, err)
	}

	var info AgentInfo
	if err := c.readJSONBlob(oldHash, &info); err != nil {
		return err
	}

	info.HeartbeatAt = time.Now().UTC()

	newHash, err := c.writeJSONBlob(info)
	if err != nil {
		return err
	}

	return c.Repo.UpdateRefCAS(ref, newHash, oldHash)
}

// DeregisterAgent removes an agent and all its claims and watches.
func (c *Coordinator) DeregisterAgent(id string) error {
	var cleanupErrs []error

	// Remove claims still owned by this agent (never deleting transferred leases).
	claims, err := c.ListClaims()
	if err != nil && !strings.Contains(err.Error(), "not found") {
		return fmt.Errorf("list claims for cleanup: %w", err)
	}
	for _, cl := range claims {
		if cl.Agent == id {
			if err := c.ReleaseClaimIfOwned(cl.EntityKeyHash, id); err != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("release claim %s: %w", cl.EntityKeyHash, err))
			}
		}
	}

	// Remove watches owned by this agent
	watches, err := c.ListWatches()
	if err == nil {
		for _, w := range watches {
			if w.Agent == id {
				if err := c.ReleaseWatch(w.EntityKeyHash, id); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("release watch %s: %w", w.EntityKeyHash, err))
				}
			}
		}
	}

	// Publish feed event while agent ref is still resolvable
	_ = c.PublishToFeed("agent_left", map[string]any{
		"reason": "done",
	})

	// Remove agent ref
	ref := refPath("agents", id)
	var refErr error
	deleted := false
	for attempts := 0; attempts < 4; attempts++ {
		h, err := c.Repo.ResolveRef(ref)
		if err != nil {
			deleted = true // already gone
			break
		}
		if err := c.Repo.DeleteRefCAS(ref, h); err != nil {
			if errors.Is(err, repopkg.ErrRefCASMismatch) {
				continue
			}
			if strings.Contains(err.Error(), "not found") {
				deleted = true
				break
			}
			refErr = err
			break
		}
		deleted = true
		break
	}
	if !deleted && refErr == nil {
		refErr = fmt.Errorf("deregister agent %s: delete ref %q failed after retries", id, ref)
	}
	if refErr != nil {
		cleanupErrs = append(cleanupErrs, refErr)
	}
	return errors.Join(cleanupErrs...)
}

// GCStaleAgents removes agents whose heartbeat is older than StaleThreshold.
// Each stale agent's exact observed ref hash is CAS-deleted before releasing
// its leases so a concurrent heartbeat renewal prevents accidental eviction.
func (c *Coordinator) GCStaleAgents() ([]AgentInfo, error) {
	refs, err := c.Repo.ListRefs("coord/agents")
	if err != nil {
		return nil, err
	}

	var removed []AgentInfo
	cutoff := time.Now().UTC().Add(-c.Config.StaleThreshold)
	for _, observedHash := range refs {
		var a AgentInfo
		if err := c.readJSONBlob(observedHash, &a); err != nil {
			continue
		}
		if !a.HeartbeatAt.Before(cutoff) {
			continue
		}
		// Atomically claim eviction of the exact observed stale state first.
		ref := refPath("agents", a.ID)
		if err := c.Repo.DeleteRefCAS(ref, observedHash); err != nil {
			continue // renewed concurrently or already removed
		}
		// Release claims and watches still owned by the evicted agent.
		if claims, err := c.ListClaims(); err == nil {
			for _, cl := range claims {
				if cl.Agent == a.ID {
					_ = c.ReleaseClaimIfOwned(cl.EntityKeyHash, a.ID)
				}
			}
		}
		if watches, err := c.ListWatches(); err == nil {
			for _, w := range watches {
				if w.Agent == a.ID {
					_ = c.ReleaseWatch(w.EntityKeyHash, a.ID)
				}
			}
		}
		removed = append(removed, a)
	}
	return removed, nil
}

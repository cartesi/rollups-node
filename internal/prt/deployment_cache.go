// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"sync"

	"github.com/cartesi/rollups-node/internal/repository"
)

// The observer publishes values. Readers fence their database reads with the
// revision, without holding the mutex during database or protocol calls.
type deploymentCapture struct {
	revision uint64
	snapshot deploymentSnapshot
}

type deploymentCache struct {
	mu       sync.RWMutex
	revision uint64
	entries  map[repository.DeploymentIdentity]deploymentCapture
}

func (c *deploymentCache) capture(key repository.DeploymentIdentity) deploymentCapture {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[key]
	if !ok {
		entry.snapshot.State = deploymentNone
	}
	return entry
}

func (c *deploymentCache) same(key repository.DeploymentIdentity, captured deploymentCapture) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.entries[key].revision == captured.revision
}

func (c *deploymentCache) publish(key repository.DeploymentIdentity, snapshot deploymentSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[repository.DeploymentIdentity]deploymentCapture)
	}
	c.revision++
	c.entries[key] = deploymentCapture{revision: c.revision, snapshot: snapshot}
}

func (c *deploymentCache) requestRecheck(key repository.DeploymentIdentity, captured deploymentCapture) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if ok && entry.revision == captured.revision {
		entry.snapshot.Recheck = true
		c.entries[key] = entry
	}
}

func (c *deploymentCache) removeInactive(active map[repository.DeploymentIdentity]struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.entries {
		if _, ok := active[key]; !ok {
			delete(c.entries, key)
		}
	}
}

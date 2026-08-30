package managedruntime

import "github.com/pilprod/yourown-chat-local-agent-host/internal/managedslotlock"

type slotLifecycleLock = managedslotlock.Lock

func acquireSlotLifecycleLock(config Config) (*slotLifecycleLock, error) {
	return managedslotlock.Acquire(config.SlotID, config.SlotDirectory)
}

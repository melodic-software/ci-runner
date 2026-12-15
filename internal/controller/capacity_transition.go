package controller

import "github.com/melodic-software/ci-runner/internal/model"

func sequenceCapacityTransfer(previous model.ObservedState, planned map[string]int) map[string]int {
	current := make(map[string]int, len(previous.Pools))
	uncertain := make(map[string]bool)
	for _, pool := range previous.Pools {
		current[pool.ID] = max(pool.MaxCapacity, 0)
		if _, present := planned[pool.ID]; present && pool.ScaleSetID > 0 && !pool.CapacityAcknowledged {
			uncertain[pool.ID] = true
		}
	}

	hasDecrease := false
	for poolID, capacity := range planned {
		if capacity < current[poolID] {
			hasDecrease = true
			break
		}
	}
	result := make(map[string]int, len(planned))
	for poolID, capacity := range planned {
		capacity = max(capacity, 0)
		waitForPeer := len(uncertain) > 1 || (len(uncertain) == 1 && !uncertain[poolID])
		if (hasDecrease || waitForPeer) && capacity > current[poolID] {
			capacity = current[poolID]
		}
		result[poolID] = capacity
	}
	return result
}

package model

// VMRuntimeStatusUpdate pairs root liveness with the previously read SQLite projection.
type VMRuntimeStatusUpdate struct {
	VMID           string
	Revision       string
	PreviousStatus VMStatus
	Status         VMStatus
}

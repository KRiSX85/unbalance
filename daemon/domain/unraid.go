package domain

import (
	"time"
)

// Unraid -
type Unraid struct {
	NumDisks     uint64    `json:"numDisks"`
	NumProtected uint64    `json:"numProtected"`
	Synced       time.Time `json:"synced"`
	SyncErrs     uint64    `json:"syncErrs"`
	Resync       uint64    `json:"resync"`
	ResyncPos    uint64    `json:"resyncPos"`
	State        string    `json:"state"`
	Size         uint64    `json:"size"`
	Free         uint64    `json:"free"`
	Disks        []*Disk   `json:"disks"`
	BlockSize    uint64    `json:"-"`
	// ArrayDiskIssues lists "<name>: <status>" for every assigned Data or
	// Parity disk whose status is not DISK_OK, and every assigned Data disk
	// that is not verifiably mounted. Parity disks are not part of Disks, so
	// this is the only place their health is recorded.
	ArrayDiskIssues []string `json:"arrayDiskIssues,omitempty"`
	// ResyncKnown is true only when var.ini contained parseable mdResync and
	// mdResyncPos values. Missing or unreadable parity state must block real
	// Auto Gather work rather than read as "no parity activity".
	ResyncKnown bool `json:"resyncKnown"`
}

// AutoGatherArrayGate is the read-only view of whether real Auto Gather work
// may run right now (array started, no parity activity, healthy disks, Mover idle).
type AutoGatherArrayGate struct {
	Busy       bool     `json:"busy"`
	Reason     string   `json:"reason,omitempty"`
	State      string   `json:"state,omitempty"`
	Resync     uint64   `json:"resync"`
	ResyncPos  uint64   `json:"resyncPos"`
	DiskIssues []string `json:"diskIssues,omitempty"`
	Mover      bool     `json:"mover"`
	MoverInfo  string   `json:"moverInfo,omitempty"`
	CheckedAt  string   `json:"checkedAt"`
}

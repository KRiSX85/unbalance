package domain

// Command -
type Command struct {
	ID          string `json:"id"`
	Src         string `json:"src"`
	Dst         string `json:"dst"`
	Entry       string `json:"entry"`
	Size        uint64 `json:"size"`
	Transferred uint64 `json:"transferred"`
	Status      int    `json:"status"`
	Reason      string `json:"reason"`
	// Removed/Retained count source entries handled by verified deletion
	// (Move operations). Retained > 0 means the source was not fully removed.
	Removed  int `json:"removed,omitempty"`
	Retained int `json:"retained,omitempty"`
	// DstMount is the destination mount admitted for a real Auto Gather
	// transfer. It is only meaningful while that operation runs, so it is
	// never serialized: history and replays do not carry it.
	DstMount *MountIdentity `json:"-"`
}

// MountIdentity identifies one kernel mount, from /proc/self/mountinfo. Two
// values are equal only for the same mount of the same filesystem.
type MountIdentity struct {
	ID     string // mount ID; the kernel may reuse it after an unmount
	Device string // major:minor of the mounted filesystem
	Root   string // path within the filesystem that is mounted
	FsType string
	Source string
}

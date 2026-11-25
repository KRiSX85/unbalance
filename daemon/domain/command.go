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
}

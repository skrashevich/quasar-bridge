package platform

// Media is the payload of player.command and player.event. OutputID is
// opaque and unique for each play, including a restart of the same URL.
// A nil Format means encoded media. Raw sources must specify PCM format.
type Media struct {
	URL        string  `json:"url,omitempty"`
	Format     *Format `json:"format,omitzero"`
	Title      string  `json:"title,omitempty"`
	Subtitle   string  `json:"subtitle,omitempty"`
	ArtworkURL string  `json:"artwork_url,omitempty"`
	Provider   string  `json:"provider,omitempty"`
	DurationMS int64   `json:"duration_ms,omitzero"`
	OffsetMS   int64   `json:"offset_ms,omitzero"`
	Live       bool    `json:"live,omitzero"`
}

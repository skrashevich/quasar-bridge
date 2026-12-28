// Package airplayrpc defines the line-delimited JSON protocol between Bridge
// and the optional receiver. It has no dependency on the audio stack.
package airplayrpc

type Config struct {
	Disabled        bool     `json:"disabled"`
	Name            string   `json:"name"`
	Interface       string   `json:"interface"`
	ListenAddress   string   `json:"listen_address"`
	DataDir         string   `json:"data_dir"`
	Aplay           string   `json:"aplay"`
	Device          string   `json:"device"`
	OutputDelayMS   *int     `json:"output_delay_ms"`
	InitialVolumeDB *float64 `json:"initial_volume_db"`
}

type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
)

type Status struct {
	State     State   `json:"state"`
	Name      string  `json:"name"`
	Address   string  `json:"address"`
	Error     string  `json:"error"`
	Connected bool    `json:"connected"`
	Playing   bool    `json:"playing"`
	VolumeDB  float64 `json:"volume_db"`
}

type Request struct {
	Text     string         `json:"text,omitempty"`
	Args     map[string]any `json:"args,omitempty"`
	Method   string         `json:"method"`
	Config   *Config        `json:"config,omitempty"`
	Action   string         `json:"action,omitempty"`
	VolumeDB float64        `json:"volume_db"`
}

type Response struct {
	Message string `json:"message,omitempty"`
	Status  Status `json:"status"`
	Error   string `json:"error,omitempty"`
}

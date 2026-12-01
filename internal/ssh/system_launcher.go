package ssh

type systemLaunchSpec struct {
	Program string `json:"program"`
	Config  string `json:"config,omitempty"`
}

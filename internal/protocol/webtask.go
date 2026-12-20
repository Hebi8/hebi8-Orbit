package protocol

// Web tasks use a separate user-operated channel. They never impersonate ACP
// agents and cannot inherit an ACP session's permissions or repository anchor.
const RunnerCapWebTask = "webtask.v1"

type WebTaskPreview struct {
	Ticket      string `json:"ticket"`
	MachineID   string `json:"machineId"`
	AccountHint string `json:"accountHint"`
	Scope       string `json:"scope"`
	Characters  int    `json:"characters"`
	Rev         int64  `json:"rev"`
	Archive     bool   `json:"archive"`
	Fixture     bool   `json:"fixture"`
	Reviewer    bool   `json:"reviewer"`
}

type WebTaskEvent struct {
	Actor string `json:"actor,omitempty"`
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	At    int64  `json:"at"`
}

type WebTaskCard struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Actionable bool   `json:"actionable"`
	Auto       bool   `json:"auto"`
}

type WebTask struct {
	Thread       string         `json:"thread,omitempty"`
	ArchiveIssue string         `json:"archiveIssue,omitempty"`
	ID           string         `json:"id"`
	Origin       string         `json:"origin"`
	MachineID    string         `json:"machineId"`
	Prompt       string         `json:"prompt"`
	Inject       bool           `json:"inject"`
	Policy       string         `json:"policy"`
	Phase        string         `json:"phase"`
	Version      int64          `json:"version"`
	CreatedAt    int64          `json:"createdAt"`
	UpdatedAt    int64          `json:"updatedAt"`
	Issue        string         `json:"issue,omitempty"`
	Answer       string         `json:"answer,omitempty"`
	Events       []WebTaskEvent `json:"events"`
	Card         *WebTaskCard   `json:"card,omitempty"`
	Archive      string         `json:"archive"`
	Fixture      bool           `json:"fixture"`
	Bound        bool           `json:"bound"`
}

type WebTaskList struct {
	Machines []string  `json:"machines"`
	Tasks    []WebTask `json:"tasks"`
}

type WebTaskRequest struct {
	Op         string `json:"op"`
	ID         string `json:"id,omitempty"`
	MachineID  string `json:"machineId,omitempty"`
	Prompt     string `json:"prompt,omitempty"`
	Inject     bool   `json:"inject,omitempty"`
	Policy     string `json:"policy,omitempty"`
	ConfirmAll bool   `json:"confirmAll,omitempty"`
	Version    int64  `json:"version,omitempty"`
	CardID     string `json:"cardId,omitempty"`
}

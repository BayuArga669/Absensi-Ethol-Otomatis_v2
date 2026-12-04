package ethol

import "encoding/json"

type dcGatewayBotResponse struct {
	URL string `json:"url"`
}

type dcGatewayPayload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

type dcGatewayOutbound struct {
	Op int `json:"op"`
	D  any `json:"d"`
}

type dcHelloData struct {
	HeartbeatInterval int `json:"heartbeat_interval"`
}

type dcIdentifyProperties struct {
	OS      string `json:"os"`
	Browser string `json:"browser"`
	Device  string `json:"device"`
}

type dcIdentifyData struct {
	Token      string               `json:"token"`
	Intents    int                  `json:"intents"`
	Properties dcIdentifyProperties `json:"properties"`
}

type dcResumeData struct {
	Token     string `json:"token"`
	SessionID string `json:"session_id"`
	Seq       int64  `json:"seq"`
}

type dcUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Bot      bool   `json:"bot"`
}

type dcReadyData struct {
	User             dcUser `json:"user"`
	SessionID        string `json:"session_id"`
	ResumeGatewayURL string `json:"resume_gateway_url"`
}

type dcMessageCreate struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id"`
	Content   string `json:"content"`
	Author    dcUser `json:"author"`
}

type dcMessageReference struct {
	MessageID       string `json:"message_id"`
	FailIfNotExists bool   `json:"fail_if_not_exists"`
}

type dcAllowedMentions struct {
	Parse []string `json:"parse"`
}

type dcSendMessagePayload struct {
	Content          string              `json:"content"`
	MessageReference *dcMessageReference `json:"message_reference,omitempty"`
	AllowedMentions  *dcAllowedMentions  `json:"allowed_mentions,omitempty"`
}

type dcRateLimitBody struct {
	Message    string  `json:"message"`
	RetryAfter float64 `json:"retry_after"`
}

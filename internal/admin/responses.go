package admin

import (
	"encoding/json"
	"time"
)

// The JSON views of the admin listener. Each handler converts the internal
// struct into one of these types, so a field added to an internal struct (a
// token, say) never reaches a client by accident: the conversion stops
// compiling until the field is added here too, on purpose. The keys are the
// ones the views had when they serialized the internal structs.

type sessionSummaryResponse struct {
	SessionID   string    `json:"SessionID"`
	Subject     string    `json:"Subject"`
	Email       string    `json:"Email"`
	ServerCount int       `json:"ServerCount"`
	ToolCount   int       `json:"ToolCount"`
	LastSeen    time.Time `json:"LastSeen"`
}

type serverEntryResponse struct {
	Name        string    `json:"Name"`
	Issuer      string    `json:"Issuer"`
	Transport   string    `json:"Transport"`
	Pooled      bool      `json:"Pooled"`
	CreatedAt   time.Time `json:"CreatedAt"`
	LastUsedAt  time.Time `json:"LastUsedAt"`
	TokenExpiry time.Time `json:"TokenExpiry"`
	ToolCount   int       `json:"ToolCount"`
	ToolNames   []string  `json:"ToolNames"`
	RsrcCount   int       `json:"RsrcCount"`
	PromptCount int       `json:"PromptCount"`
}

// sessionDetailResponse has no field for the raw tokens: only their decoded
// header and payload, with the signature dropped (see DecodeJWT).
type sessionDetailResponse struct {
	SessionID     string                 `json:"SessionID"`
	Subject       string                 `json:"Subject"`
	Email         string                 `json:"Email"`
	Servers       []serverEntryResponse  `json:"Servers"`
	DecodedTokens []decodedTokenResponse `json:"decodedTokens"`
}

type decodedTokenResponse struct {
	Label   string          `json:"Label"`
	Header  json.RawMessage `json:"Header"`
	Payload json.RawMessage `json:"Payload"`
	Error   string          `json:"Error"`
}

type mcpSummaryResponse struct {
	Name         string    `json:"Name"`
	URL          string    `json:"URL"`
	Namespace    string    `json:"Namespace"`
	Status       string    `json:"Status"`
	Issuer       string    `json:"Issuer"`
	RequiresAuth bool      `json:"RequiresAuth"`
	LastUpdate   time.Time `json:"LastUpdate"`
}

type mcpDetailResponse struct {
	mcpSummaryResponse
	ToolPrefix string `json:"ToolPrefix"`
	Scope      string `json:"Scope"`
}

func newSessionSummaryResponses(sessions []SessionSummary) []sessionSummaryResponse {
	out := make([]sessionSummaryResponse, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, sessionSummaryResponse(s))
	}
	return out
}

func newSessionDetailResponse(d *SessionDetail, decoded []*DecodedJWT) sessionDetailResponse {
	servers := make([]serverEntryResponse, 0, len(d.Servers))
	for _, e := range d.Servers {
		servers = append(servers, serverEntryResponse(e))
	}
	tokens := make([]decodedTokenResponse, 0, len(decoded))
	for _, t := range decoded {
		tokens = append(tokens, decodedTokenResponse(*t))
	}
	return sessionDetailResponse{
		SessionID:     d.SessionID,
		Subject:       d.Subject,
		Email:         d.Email,
		Servers:       servers,
		DecodedTokens: tokens,
	}
}

func newMCPSummaryResponse(m MCPSummary) mcpSummaryResponse {
	return mcpSummaryResponse(m)
}

func newMCPSummaryResponses(servers []MCPSummary) []mcpSummaryResponse {
	out := make([]mcpSummaryResponse, 0, len(servers))
	for _, m := range servers {
		out = append(out, newMCPSummaryResponse(m))
	}
	return out
}

func newMCPDetailResponse(d *MCPDetail) mcpDetailResponse {
	return mcpDetailResponse{
		mcpSummaryResponse: newMCPSummaryResponse(d.MCPSummary),
		ToolPrefix:         d.ToolPrefix,
		Scope:              d.Scope,
	}
}

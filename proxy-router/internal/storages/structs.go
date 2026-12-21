package storages

import (
	"math/big"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

type Session struct {
	Id            string
	UserAddr      string
	ProviderAddr  string
	AgentUsername string
	EndsAt        *big.Int
	ModelID       string

	TPSScaled1000Arr []int
	TTFTMsArr        []int
	InputTokens      int
	OutputTokens     int
	FailoverEnabled  bool
	DirectPayment    bool
	IsTee            bool

	// TeeMode is how the session was opened: nearrelay.Scheme or one of
	// sessionrepo.TeeMode*. Empty when it is not a TEE session, or when this node
	// did not open it or did so in an older version.
	TeeMode string
	// ServedModel, LastReplyID and LastReceipt describe the last reply of a
	// session served through a NEAR relay: the NEAR model id, the completion id
	// and the outcome of its receipt check.
	ServedModel string
	LastReplyID string
	LastReceipt string
}

type User struct {
	Addr   string
	PubKey string
	Url    string

	// Capabilities and CapabilitiesAt cache a provider's signed
	// network.capabilities answer on the consumer side (unix seconds). Zero
	// CapabilitiesAt means never asked; records written by older builds load
	// with that zero value and are refreshed on first use.
	Capabilities   []string `json:",omitempty"`
	CapabilitiesAt int64    `json:",omitempty"`
}

type PromptActivity struct {
	SessionID string
	StartTime int64
	EndTime   int64
}

type AgentUser struct {
	Username    string
	Password    string
	Perms       []string
	Allowances  map[string]lib.BigInt
	IsConfirmed bool
}

type AllowanceRequest struct {
	Username  string
	Token     string
	Allowance lib.BigInt
}

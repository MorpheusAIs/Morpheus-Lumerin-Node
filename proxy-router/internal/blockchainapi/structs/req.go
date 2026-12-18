package structs

import (
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/ethereum/go-ethereum/common"
)

type OpenSessionRequest struct {
	Approval      lib.HexString `json:"approval" binding:"required" validate:"hexadecimal" format:"hex" example:"0x1234" swaggertype:"string"`
	ApprovalSig   lib.HexString `json:"approvalSig" binding:"required" validate:"hexadecimal" format:"hex" example:"0x1234" swaggertype:"string"`
	Stake         *lib.BigInt   `json:"stake" binding:"required" validate:"number,gt=0" example:"123000000000" swaggertype:"integer"`
	DirectPayment bool          `json:"directPayment" binding:"omitempty"`
	// FromPool true draws the stake only from the delegate-staking pool of the
	// proxy-router wallet, so the approval must name that wallet, and fails
	// when the pool cannot cover it. Pool sessions are stake-only: true cannot
	// be combined with directPayment. Omitted or false, the router chooses: the
	// pool when its available stake covers the whole stake and the approval
	// names this wallet, otherwise the wallet's own MOR.
	FromPool bool `json:"fromPool" binding:"omitempty"`
}

type AmountReq struct {
	Amount *lib.BigInt `json:"amount" binding:"required" validate:"number,gt=0" swaggertype:"integer"`
}

type SendRequest struct {
	To     common.Address `json:"to" binding:"required" validate:"eth_addr"`
	Amount *lib.BigInt    `json:"amount" binding:"required" validate:"number,gt=0" swaggertype:"integer"`
}

type PathHex32ID struct {
	ID lib.Hash `uri:"id" binding:"required" validate:"hex32" format:"hex" example:"0x1234"`
}

type PathEthAddrID struct {
	ID lib.Address `uri:"id" binding:"required" validate:"eth_addr"`
}

type QueryOffsetLimitOrder struct {
	Offset lib.BigInt `form:"offset,default=0" binding:"omitempty" validate:"number,gte=0" example:"0" swaggertype:"integer"`
	Limit  uint8      `form:"limit,default=10" binding:"omitempty" validate:"number,gte=1" example:"10"`
	Order  string     `form:"order,default=asc" binding:"omitempty" validate:"oneof=asc desc" example:"asc"`
}

type QueryOffsetLimitOrderNoDefault struct {
	Offset lib.BigInt `form:"offset,default=0" binding:"omitempty" validate:"number,gte=0" example:"0" swaggertype:"integer"`
	Limit  uint8      `form:"limit,default=0" binding:"omitempty" validate:"number,gte=1" example:"10"`
	Order  string     `form:"order,default=asc" binding:"omitempty" validate:"oneof=asc desc" example:"asc"`
}

type QueryPageLimit struct {
	Page  uint64 `form:"page,default=0"   binding:"omitempty" validate:"number"`
	Limit uint8  `form:"limit,default=10" binding:"omitempty" validate:"number"`
}

type QuerySpender struct {
	Spender lib.Address `form:"spender" binding:"required" validate:"eth_addr"`
}

type QueryApprove struct {
	*QuerySpender
	Amount *lib.BigInt `form:"amount" binding:"required" validate:"number,gt=0" swaggertype:"integer"`
}

type QueryUser struct {
	User lib.Address `form:"user" binding:"required" validate:"eth_addr"`
}

type QueryProvider struct {
	Provider lib.Address `form:"provider" binding:"required" validate:"eth_addr"`
}

type OpenSessionWithDurationRequest struct {
	SessionDuration *lib.BigInt `json:"sessionDuration" swaggertype:"integer"`
	// DirectPayment pays the provider out of the amount escrowed for this
	// session instead of out of the emissions pool. Opening against a chosen
	// bid used to force staking, so a consumer picking their own provider had
	// no way to pay directly.
	DirectPayment bool `json:"directPayment" binding:"omitempty"`
	// RejectExisting asks the router to refuse this open when the wallet already
	// has a live session for the bid's model. It mirrors the field of the same
	// name on OpenSessionWithFailover: a consumer who picks their own provider
	// is choosing a route to a model, not asking for a second session, and
	// without this the by-bid route was the one way to lock a second lot of MOR
	// against a model the wallet was already paying for. Opt-in for the same
	// reason as on the by-model route, so callers that deliberately run parallel
	// sessions keep working.
	RejectExisting bool `json:"rejectExisting" binding:"omitempty"`
	// MaxStakeWei caps how much MOR a gateway-managed session is allowed to
	// stake, letting a companion gateway enforce a spending ceiling on behalf
	// of the wallet it manages.
	MaxStakeWei *lib.BigInt `json:"maxStakeWei" binding:"omitempty" swaggertype:"integer"`
	// FromPool true draws the stake only from the delegate-staking pool of the
	// proxy-router wallet and fails when the pool cannot cover it. It cannot
	// be combined with directPayment. Omitted or false, the router chooses: the
	// pool when its available stake covers the whole stake, otherwise the
	// wallet's own MOR.
	FromPool bool `json:"fromPool" binding:"omitempty"`
}

// QueryOpenSessionEstimate selects what to quote: a session length, a payment
// method, and optionally one specific bid rather than the top-scored one.
type QueryOpenSessionEstimate struct {
	SessionDuration *lib.BigInt `form:"sessionDuration" binding:"required" validate:"number,gt=0" swaggertype:"integer"`
	DirectPayment   bool        `form:"directPayment" binding:"omitempty"`
	BidID           string      `form:"bidId" binding:"omitempty" validate:"omitempty,hex32"`
	// FromPool true quotes an open only from the delegate-staking pool of the
	// proxy-router wallet. Omitted or false, the quote names the source the
	// router would choose.
	FromPool bool `form:"fromPool" binding:"omitempty"`
}

type OpenSessionWithFailover struct {
	SessionDuration *lib.BigInt `json:"sessionDuration" swaggertype:"integer"`
	DirectPayment   bool        `json:"directPayment" binding:"omitempty"`
	Failover        bool        `json:"failover" binding:"omitempty"`
	// RejectExisting asks the router to refuse this open when the wallet already
	// has a live session for the same model. It is opt-in so existing API and
	// mobile callers that intentionally manage multiple sessions keep their
	// current behaviour.
	RejectExisting bool `json:"rejectExisting" binding:"omitempty"`
	// OmitProvider excludes a provider from bid selection, e.g. one whose
	// backend just failed a prompt (impaired provider failover).
	OmitProvider lib.Address `json:"omitProvider" binding:"omitempty" swaggertype:"string" example:"0x1234567890abcdef1234567890abcdef12345678"`
	// FromPool true draws the stake only from the delegate-staking pool of the
	// proxy-router wallet and fails when the pool cannot cover it. It cannot
	// be combined with directPayment. Omitted or false, the router chooses: the
	// pool when its available stake covers the whole stake, otherwise the
	// wallet's own MOR.
	FromPool bool `json:"fromPool" binding:"omitempty"`
}

type CreateBidRequest struct {
	ModelID        string      `json:"modelID" binding:"required" validate:"hex32"`
	PricePerSecond *lib.BigInt `json:"pricePerSecond" binding:"required" validate:"number,gt=0" swaggertype:"integer"`
}

type CreateProviderRequest struct {
	Stake    *lib.BigInt `json:"stake" binding:"required" validate:"number" example:"123000000000" swaggertype:"integer"`
	Endpoint string      `json:"endpoint" binding:"required" validate:"string" example:"mycoolmornode.domain.com:3989"`
}

type CreateModelRequest struct {
	ID     string      `json:"id" binding:"omitempty" validate:"hex32" example:"0x1234"`
	IpfsID string      `json:"ipfsID" binding:"required" validate:"hex32" example:"0x1234"`
	Fee    *lib.BigInt `json:"fee" binding:"required" validate:"number" example:"123000000000" swaggertype:"integer"`
	Stake  *lib.BigInt `json:"stake" binding:"required" validate:"number" example:"123000000000" swaggertype:"integer"`
	Name   string      `json:"name" binding:"required" validate:"min=1,max=64" example:"Llama 2.0"`
	Tags   []string    `json:"tags" binding:"required" validate:"min=1,max=64,dive,min=1,max=64" example:"LLM"`
}

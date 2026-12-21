package sessionrepo

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// The TEE modes of a session besides nearrelay.Scheme.
const (
	// TeeModeSecretVM: the provider itself runs in an attested SecretVM.
	TeeModeSecretVM = "secretvm"
	// TeeModeNone: opened in the ordinary way, without a TEE check. That is a
	// session opened by hand, or one on a model without the tee tag that the
	// provider relayed before.
	TeeModeNone = "none"
)

type SessionModel struct {
	id            common.Hash
	userAddr      common.Address
	providerAddr  common.Address
	agentUsername string
	endsAt        *big.Int
	modelID       common.Hash

	tpsScaled1000Arr []int
	ttftMsArr        []int
	inputTokens      int
	outputTokens     int
	failoverEnabled  bool
	directPayment    bool
	isTee            bool
	teeMode          string
	servedModel      string
	lastReplyID      string
	lastReceipt      string
}

func (s *SessionModel) ID() common.Hash {
	return s.id
}

func (s *SessionModel) UserAddr() common.Address {
	return s.userAddr
}

func (s *SessionModel) ProviderAddr() common.Address {
	return s.providerAddr
}

func (s *SessionModel) AgentUsername() string {
	return s.agentUsername
}

func (s *SessionModel) EndsAt() *big.Int {
	// copy big.Int so that the original value is not modified
	return new(big.Int).Set(s.endsAt)
}

func (s *SessionModel) GetStats() (tpsScaled1000Arr []int, ttftMsArr []int) {
	return s.tpsScaled1000Arr, s.ttftMsArr
}

func (s *SessionModel) ModelID() common.Hash {
	return s.modelID
}

func (s *SessionModel) FailoverEnabled() bool {
	return s.failoverEnabled
}

func (s *SessionModel) DirectPayment() bool {
	return s.directPayment
}

func (s *SessionModel) AddStats(tpsScaled1000 int, ttftMs int, inputTokens int, outputTokens int) {
	s.tpsScaled1000Arr = append(s.tpsScaled1000Arr, tpsScaled1000)
	s.ttftMsArr = append(s.ttftMsArr, ttftMs)
	s.inputTokens += inputTokens
	s.outputTokens += outputTokens
}

func (s *SessionModel) InputTokens() int {
	return s.inputTokens
}

func (s *SessionModel) OutputTokens() int {
	return s.outputTokens
}

func (s *SessionModel) SetFailoverEnabled(enabled bool) {
	s.failoverEnabled = enabled
}

func (s *SessionModel) SetAgentUsername(username string) {
	s.agentUsername = username
}

func (s *SessionModel) IsTee() bool {
	return s.isTee
}

func (s *SessionModel) SetIsTee(v bool) {
	s.isTee = v
}

// TeeMode is how the session was opened: nearrelay.Scheme, TeeModeSecretVM,
// TeeModeNone, or empty when that is unknown or the session is not a TEE one.
func (s *SessionModel) TeeMode() string {
	return s.teeMode
}

func (s *SessionModel) SetTeeMode(mode string) {
	s.teeMode = mode
}

// ServedModel is the NEAR model id of the last reply of a relayed session.
func (s *SessionModel) ServedModel() string {
	return s.servedModel
}

// LastReply returns the completion id of the last reply of a relayed session and
// the state of its receipt check. The id is empty until the check has ended.
func (s *SessionModel) LastReply() (id string, receipt string) {
	return s.lastReplyID, s.lastReceipt
}

func (s *SessionModel) SetLastReply(servedModel string, id string, receipt string) {
	s.servedModel = servedModel
	s.lastReplyID = id
	s.lastReceipt = receipt
}

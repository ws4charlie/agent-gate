package x402_test

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// G3a: the ref records the chain of the domain it is signed in, so one token
// address on two chains gives two refs that say which chain.
func TestAuthRefRecordsTheChain(t *testing.T) {
	usdc := common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e")
	a := x402.Auth{From: common.HexToAddress("0x01"), Value: big.NewInt(1), ValidBefore: big.NewInt(9)}
	for chain, want := range map[int64]string{31337: "eip155:31337", 84532: "eip155:84532"} {
		r := x402.NewAuthRef(a, x402.Domain{ChainID: big.NewInt(chain), Contract: usdc})
		back, err := x402.DecodeAuthRef(r.Encode())
		if err != nil || back.Chain != want || back.Token != usdc {
			t.Fatalf("chain %d: %+v %v", chain, back, err)
		}
	}
	if r := x402.NewAuthRef(a, x402.Domain{Contract: usdc}); r.Chain != "" {
		t.Fatalf("no chain id, chain %q", r.Chain)
	}
	old, err := x402.DecodeAuthRef(`{"from":"0x0000000000000000000000000000000000000001","nonce":"0x0000000000000000000000000000000000000000000000000000000000000000","value":"1","validBefore":9,"token":"0x036CbD53842c5426634e7929541eC2318f3dCF7e"}`)
	if err != nil || old.Chain != "" {
		t.Fatalf("an old ref: %+v %v", old, err)
	}
}

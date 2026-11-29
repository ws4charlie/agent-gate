package policy

import (
	"errors"
	"regexp"
	"strings"
)

// Assets are named by CAIP-19 ids: eip155:<chain id>/erc20:<contract>, kept in
// lower case so that two spellings of one contract compare equal.

var (
	caip19RE = regexp.MustCompile(`^eip155:([1-9][0-9]{0,18})/erc20:(0x[0-9a-fA-F]{40})$`)
	pairRE   = regexp.MustCompile(`^eip155:([1-9][0-9]{0,18}):(0x[0-9a-fA-F]{40})$`)
	caip2RE  = regexp.MustCompile(`^eip155:([1-9][0-9]{0,18})$`)
	addrRE   = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
)

// ErrBadAsset is returned for an asset id that is not one of the accepted forms.
var ErrBadAsset = errors.New("policy: an asset is a CAIP-19 id eip155:<chain id>/erc20:<0x contract> or a pair eip155:<chain id>:<0x contract>")

// CanonicalAsset reads an asset allowlist entry and returns its canonical
// CAIP-19 id. It takes the CAIP-19 id itself or the shorter chain and
// contract pair "eip155:<chain id>:<0x contract>".
func CanonicalAsset(s string) (string, error) {
	s = strings.TrimSpace(s)
	m := caip19RE.FindStringSubmatch(s)
	if m == nil {
		m = pairRE.FindStringSubmatch(s)
	}
	if m == nil {
		return "", ErrBadAsset
	}
	return "eip155:" + m[1] + "/erc20:" + strings.ToLower(m[2]), nil
}

// AssetID names the asset of an x402 payment: network is the CAIP-2 chain id
// the requirements name (eip155:<chain id>) and contract the token address.
// ok is false when either cannot be read; the caller must then refuse the
// payment, since an unnamed asset cannot be checked against an allowlist.
func AssetID(network, contract string) (string, bool) {
	m := caip2RE.FindStringSubmatch(strings.TrimSpace(network))
	contract = strings.TrimSpace(contract)
	if m == nil || !addrRE.MatchString(contract) {
		return "", false
	}
	return "eip155:" + m[1] + "/erc20:" + strings.ToLower(contract), true
}

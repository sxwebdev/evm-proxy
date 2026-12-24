package main

import (
	"slices"
	"strconv"
	"strings"
)

// knownChain is a chain that can be named instead of given by its id.
type knownChain struct {
	Name    string   `json:"chain"`
	ID      uint64   `json:"id"`
	Aliases []string `json:"aliases,omitzero"`
}

var knownChains = []knownChain{
	{"eth", 1, []string{"ethereum", "mainnet"}},
	{"optimism", 10, []string{"op"}},
	{"cronos", 25, nil},
	{"bsc", 56, []string{"bnb", "binance"}},
	{"gnosis", 100, []string{"xdai"}},
	{"unichain", 130, nil},
	{"polygon", 137, []string{"matic", "pol"}},
	{"sonic", 146, nil},
	{"opbnb", 204, nil},
	{"fantom", 250, []string{"ftm"}},
	{"zksync", 324, []string{"zksync-era"}},
	{"polygon-zkevm", 1101, nil},
	{"moonbeam", 1284, nil},
	{"mantle", 5000, nil},
	{"base", 8453, nil},
	{"arbitrum", 42161, []string{"arb", "arbitrum-one"}},
	{"arbitrum-nova", 42170, nil},
	{"celo", 42220, nil},
	{"avalanche", 43114, []string{"avax"}},
	{"linea", 59144, nil},
	{"berachain", 80094, []string{"bera"}},
	{"blast", 81457, nil},
	{"scroll", 534352, nil},

	{"bsc-testnet", 97, nil},
	{"holesky", 17000, nil},
	{"avalanche-fuji", 43113, []string{"fuji"}},
	{"polygon-amoy", 80002, []string{"amoy"}},
	{"base-sepolia", 84532, nil},
	{"arbitrum-sepolia", 421614, nil},
	{"hoodi", 560048, nil},
	{"sepolia", 11155111, nil},
	{"optimism-sepolia", 11155420, []string{"op-sepolia"}},
}

func knownByName(name string) (knownChain, bool) {
	name = strings.ToLower(name)
	for _, k := range knownChains {
		if k.Name == name {
			return k, true
		}
		if slices.Contains(k.Aliases, name) {
			return k, true
		}
	}
	return knownChain{}, false
}

func knownByID(id uint64) (knownChain, bool) {
	for _, k := range knownChains {
		if k.ID == id {
			return k, true
		}
	}
	return knownChain{}, false
}

// parseUint reads a decimal or 0x-hex number.
func parseUint(s string) (uint64, bool) {
	var (
		n   uint64
		err error
	)
	if hex, ok := strings.CutPrefix(strings.ToLower(s), "0x"); ok {
		n, err = strconv.ParseUint(hex, 16, 64)
	} else {
		n, err = strconv.ParseUint(s, 10, 64)
	}
	return n, err == nil
}

// chainIDOf turns a known name or a number into a chain id.
func chainIDOf(ref string) (uint64, bool) {
	if k, ok := knownByName(ref); ok {
		return k.ID, true
	}
	if id, ok := parseUint(ref); ok && id > 0 {
		return id, true
	}
	return 0, false
}

// validChainName: a config name is also a path of the local proxy.
func validChainName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

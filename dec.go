package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

var hexNumberRe = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)

// quantityMethods return a single number.
var quantityMethods = map[string]bool{
	"eth_blockNumber":                      true,
	"eth_chainId":                          true,
	"eth_gasPrice":                         true,
	"eth_maxPriorityFeePerGas":             true,
	"eth_blobBaseFee":                      true,
	"eth_getBalance":                       true,
	"eth_getTransactionCount":              true,
	"eth_estimateGas":                      true,
	"eth_getBlockTransactionCountByNumber": true,
	"eth_getBlockTransactionCountByHash":   true,
	"eth_getUncleCountByBlockNumber":       true,
	"eth_getUncleCountByBlockHash":         true,
	"eth_protocolVersion":                  true,
	"net_peerCount":                        true,
	"eth_hashrate":                         true,
}

// quantityFields are the numbers in blocks, transactions, receipts, logs,
// fee history and withdrawals. Hashes, addresses and data stay hex.
var quantityFields = map[string]bool{
	"number": true, "timestamp": true, "size": true, "gasLimit": true, "gasUsed": true,
	"baseFeePerGas": true, "difficulty": true, "totalDifficulty": true, "blobGasUsed": true,
	"excessBlobGas": true, "l1BlockNumber": true,

	"blockNumber": true, "blockTimestamp": true, "transactionIndex": true, "logIndex": true,

	"value": true, "gas": true, "gasPrice": true, "maxFeePerGas": true, "maxPriorityFeePerGas": true,
	"maxFeePerBlobGas": true, "chainId": true, "type": true, "v": true, "yParity": true, "nonce": true,

	"cumulativeGasUsed": true, "effectiveGasPrice": true, "status": true, "blobGasPrice": true,
	"gasUsedForL1": true, "l1Fee": true, "l1GasUsed": true, "l1GasPrice": true, "depositNonce": true,

	"oldestBlock": true, "reward": true,

	"index": true, "validatorIndex": true, "amount": true,
}

// decimalize turns the hex numbers of a result into decimal JSON numbers, as
// far as the method and the field names tell which strings are numbers.
func decimalize(method string, v jsontext.Value) jsontext.Value {
	switch v.Kind() {
	case '"':
		var s string
		if json.Unmarshal(v, &s) != nil {
			return v
		}
		// eth_call returns data; one 32-byte word is mostly a uint256.
		if quantityMethods[method] || method == "eth_call" && len(s) == 66 {
			if n, ok := hexToDec(s); ok {
				return n
			}
		}
		return v
	case '{', '[':
		if out, err := decimalizeFields(v); err == nil {
			return out
		}
	}
	return v
}

type decFrame struct {
	object bool
	name   bool   // the next string of the object is a name
	key    string // the name of the value at hand; an array inherits it
}

func decimalizeFields(v jsontext.Value) (jsontext.Value, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(v), lenient)
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf, lenient)
	var stack []decFrame
	key := func() string {
		if len(stack) == 0 {
			return ""
		}
		return stack[len(stack)-1].key
	}
	valueDone := func() {
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].name = true
		}
	}

	for {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch tok.Kind() {
		case '{':
			stack = append(stack, decFrame{object: true, name: true})
		case '[':
			stack = append(stack, decFrame{key: key()})
		case '}', ']':
			stack = stack[:len(stack)-1]
			if err := enc.WriteToken(tok); err != nil {
				return nil, err
			}
			valueDone()
			continue
		case '"':
			if top := len(stack) - 1; top >= 0 && stack[top].object && stack[top].name {
				stack[top].key, stack[top].name = tok.String(), false
				break
			}
			if s := tok.String(); isQuantityField(key(), s) {
				if n, ok := hexToDec(s); ok {
					if err := enc.WriteValue(n); err != nil {
						return nil, err
					}
					valueDone()
					continue
				}
			}
			if err := enc.WriteToken(tok); err != nil {
				return nil, err
			}
			valueDone()
			continue
		default:
			if err := enc.WriteToken(tok); err != nil {
				return nil, err
			}
			valueDone()
			continue
		}
		if err := enc.WriteToken(tok); err != nil {
			return nil, err
		}
	}
	return jsontext.Value(bytes.TrimSpace(buf.Bytes())), nil
}

func isQuantityField(key, s string) bool {
	if !quantityFields[key] {
		return false
	}
	// The nonce of a block is 8 bytes of data, that of a transaction a number.
	return key != "nonce" || len(s) < 2+16
}

// hexToDec reads 0x-hex of any size as a decimal JSON number.
func hexToDec(s string) (jsontext.Value, bool) {
	if !hexNumberRe.MatchString(s) {
		return nil, false
	}
	n, ok := new(big.Int).SetString(s[2:], 16)
	if !ok {
		return nil, false
	}
	return jsontext.Value(n.String()), true
}

// parseUnit reads --unit: ether, gwei, wei, or a number of decimals.
func parseUnit(s string) (int, error) {
	switch strings.ToLower(s) {
	case "ether", "eth":
		return 18, nil
	case "gwei":
		return 9, nil
	case "wei":
		return 0, nil
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 && n <= 77 {
		return n, nil
	}
	return 0, errorf(kindUsage, "--unit must be ether, gwei, wei or a number of decimals (6 for USDT), got %q", s)
}

// scale divides a decimal integer result by 10^decimals, exactly: 1500000
// with 6 decimals is 1.5. Anything else is returned as it is.
func scale(v jsontext.Value, decimals int) jsontext.Value {
	digits := string(v)
	if decimals == 0 || v.Kind() != '0' || strings.ContainsAny(digits, ".eE-") {
		return v
	}
	if len(digits) <= decimals {
		digits = strings.Repeat("0", decimals-len(digits)+1) + digits
	}
	whole, frac := digits[:len(digits)-decimals], strings.TrimRight(digits[len(digits)-decimals:], "0")
	if frac == "" {
		return jsontext.Value(whole)
	}
	return jsontext.Value(whole + "." + frac)
}

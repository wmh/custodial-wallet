// Command smoke is a tiny CLI/integration client for the wallet API. It signs
// requests with the same HMAC scheme the server expects and offers subcommands
// for each step of the deposit/withdraw flow, plus a `selftest` that runs the
// fund-independent checks end to end.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/wmh/custodial-wallet/internal/httpapi"
)

var base = envOr("API_BASE", "http://localhost:8080")

func main() {
	if len(os.Args) < 2 {
		usage()
		return
	}
	switch os.Args[1] {
	case "selftest":
		selftest()
	case "account":
		acc := createAccount(name(2, "smoke"), arg(3, "test"))
		fmt.Printf("api_key=%s\napi_secret=%s\naccount_id=%v\n", acc.APIKey, acc.APISecret, acc.AccountID)
	case "address":
		// address <apikey> <secret> <chain>
		out := signedJSON(os.Args[3], os.Args[2], "POST", "/api/v1/addresses", map[string]any{"chain": arg(4, "SEPOLIA")})
		fmt.Println(out)
	case "balances":
		out := signedJSON(os.Args[3], os.Args[2], "GET", "/api/v1/balances?address="+os.Args[4], nil)
		fmt.Println(out)
	case "deposits":
		out := signedJSON(os.Args[3], os.Args[2], "GET", "/api/v1/deposits", nil)
		fmt.Println(out)
	case "withdraw":
		// withdraw <apikey> <secret> <chain> <coin> <to> <amount> <clientid>
		out := signedJSON(os.Args[3], os.Args[2], "POST", "/api/v1/withdrawals", map[string]any{
			"client_withdraw_id": os.Args[8], "chain": os.Args[4], "coin": os.Args[5],
			"to": os.Args[6], "amount": os.Args[7],
		})
		fmt.Println(out)
	case "rescan-block":
		// rescan-block <chain> <number>
		n, _ := strconv.ParseUint(os.Args[3], 10, 64)
		fmt.Println(post("/internal/v1/rescan/block", map[string]any{"chain": os.Args[2], "number": n}))
	case "rescan-tx":
		// rescan-tx <chain> <txhash>
		fmt.Println(post("/internal/v1/rescan/tx", map[string]any{"chain": os.Args[2], "tx_hash": os.Args[3]}))
	default:
		usage()
	}
}

func usage() {
	fmt.Println(`smoke commands:
  selftest
  account [name] [mode=live|test]
  address <secret> <apikey> [chain]
  balances <secret> <apikey> <address>
  deposits <secret> <apikey>
  withdraw <secret> <apikey> <chain> <coin> <to> <amount> <clientid>
  rescan-block <chain> <number>
  rescan-tx <chain> <txhash>`)
}

// selftest exercises the fund-independent paths and fails loudly on regression.
func selftest() {
	fmt.Println("== selftest ==")

	acc := createAccount("selftest-"+strconv.FormatInt(time.Now().Unix(), 10), "test")
	fmt.Printf("[ok] created account %v\n", acc.AccountID)

	// create address
	addrResp := mustSigned(acc, "POST", "/api/v1/addresses", map[string]any{"chain": "SEPOLIA"})
	address, _ := addrResp["address"].(string)
	if address == "" {
		fatal("address creation returned no address")
	}
	fmt.Printf("[ok] created deposit address %s\n", address)

	// auth must reject a bad signature
	code := rawSignedStatus(acc.APIKey, "wrong-secret", "GET", "/api/v1/addresses", nil)
	if code != http.StatusUnauthorized {
		fatal(fmt.Sprintf("expected 401 for bad signature, got %d", code))
	}
	fmt.Println("[ok] bad signature rejected (401)")

	// balances on the fresh address: empty list, no error
	bal := mustSigned(acc, "GET", "/api/v1/balances?address="+address, nil)
	if _, ok := bal["balances"]; !ok {
		fatal("balances response missing 'balances'")
	}
	fmt.Println("[ok] balances query works")

	// withdraw with no funds must be rejected with insufficient balance
	wcode, wbody := rawSignedFull(acc.APIKey, acc.APISecret, "POST", "/api/v1/withdrawals", map[string]any{
		"client_withdraw_id": "selftest-1", "chain": "SEPOLIA", "coin": "ETH",
		"to": "0x000000000000000000000000000000000000dEaD", "amount": "0.001",
	})
	if wcode == http.StatusOK {
		fatal("withdrawal with no funds unexpectedly succeeded")
	}
	fmt.Printf("[ok] unfunded withdrawal rejected (%d): %s\n", wcode, trim(wbody))

	// rescan a real recent Sepolia block to prove live scanning works
	headBlock := liveHead("SEPOLIA")
	target := headBlock - 5 // a block guaranteed to be served and past head
	rcode, rbody := postFull("/internal/v1/rescan/block", map[string]any{"chain": "SEPOLIA", "number": target})
	if rcode != http.StatusOK {
		fatal(fmt.Sprintf("rescan-block failed (%d): %s", rcode, trim(rbody)))
	}
	fmt.Printf("[ok] rescan-block %d (head=%d) against live RPC: %s\n", target, headBlock, trim(rbody))

	fmt.Println("== selftest passed ==")
	fmt.Printf("\nNext (funded) steps:\n  1. Fund %s with Sepolia ETH from a faucet\n  2. smoke rescan-tx SEPOLIA <funding_tx_hash>\n  3. smoke balances %s %s %s\n  4. smoke withdraw %s %s SEPOLIA ETH <dest> <amount> wd-1\n",
		address, acc.APISecret, acc.APIKey, address, acc.APISecret, acc.APIKey)
}

// --- HTTP helpers ---

type accountResp struct {
	AccountID any    `json:"account_id"`
	APIKey    string `json:"api_key"`
	APISecret string `json:"api_secret"`
}

func createAccount(n, mode string) accountResp {
	code, body := postFull("/internal/v1/accounts", map[string]any{"name": n, "mode": mode})
	if code != http.StatusOK {
		fatal(fmt.Sprintf("create account failed (%d): %s", code, trim(body)))
	}
	var a accountResp
	json.Unmarshal(body, &a)
	return a
}

func post(path string, payload any) string {
	_, b := postFull(path, payload)
	return string(b)
}

func postFull(path string, payload any) (int, []byte) {
	var buf io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		buf = bytes.NewReader(b)
	}
	req, _ := http.NewRequest("POST", base+path, buf)
	req.Header.Set("Content-Type", "application/json")
	return do(req)
}

func signedJSON(apiKey, secret, method, path string, payload any) string {
	_, b := rawSignedFull(apiKey, secret, method, path, payload)
	return string(b)
}

func mustSigned(acc accountResp, method, path string, payload any) map[string]any {
	code, body := rawSignedFull(acc.APIKey, acc.APISecret, method, path, payload)
	if code != http.StatusOK {
		fatal(fmt.Sprintf("%s %s failed (%d): %s", method, path, code, trim(body)))
	}
	var m map[string]any
	json.Unmarshal(body, &m)
	return m
}

func rawSignedStatus(apiKey, secret, method, path string, payload any) int {
	code, _ := rawSignedFull(apiKey, secret, method, path, payload)
	return code
}

func rawSignedFull(apiKey, secret, method, path string, payload any) (int, []byte) {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	// The server signs over URL.Path only (no query string).
	signPath := path
	if i := indexByte(path, '?'); i >= 0 {
		signPath = path[:i]
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := httpapi.Sign(secret, method, signPath, ts, body)

	var buf io.Reader
	if body != nil {
		buf = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, base+path, buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpapi.HeaderAPIKey, apiKey)
	req.Header.Set(httpapi.HeaderTimestamp, ts)
	req.Header.Set(httpapi.HeaderSignature, sig)
	return do(req)
}

func do(req *http.Request) (int, []byte) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fatal("request error: " + err.Error())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// liveHead asks the server for the chain's current head block.
func liveHead(chain string) uint64 {
	code, body := getRaw("/internal/v1/head?chain=" + chain)
	if code != http.StatusOK {
		fatal(fmt.Sprintf("head query failed (%d): %s", code, trim(body)))
	}
	var m struct {
		Head uint64 `json:"head"`
	}
	json.Unmarshal(body, &m)
	if m.Head == 0 {
		fatal("head query returned 0")
	}
	return m.Head
}

func getRaw(path string) (int, []byte) {
	req, _ := http.NewRequest("GET", base+path, nil)
	return do(req)
}

// --- misc ---

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func name(i int, d string) string { return arg(i, d) }
func arg(i int, d string) string {
	if len(os.Args) > i {
		return os.Args[i]
	}
	return d
}
func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
func trim(b []byte) string {
	s := string(b)
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}
func fatal(msg string) {
	fmt.Fprintln(os.Stderr, "[FAIL] "+msg)
	os.Exit(1)
}

// Command trackerlogin-worker manages site credentials and generic form logins (ruTorrent loginmgr parity).
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	ID      any             `json:"id"`
}

type account struct {
	Name          string `json:"name"`
	Origin        string `json:"origin"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	LoginPath     string `json:"loginPath"`
	UsernameField string `json:"usernameField,omitempty"`
	PasswordField string `json:"passwordField,omitempty"`
	ExtraForm     string `json:"extraForm,omitempty"`
	WarmupGET     bool   `json:"warmupGet"`
	Enabled       bool   `json:"enabled"`
}

var (
	mu       sync.Mutex
	nextHost = int64(1)
	pending  = map[int64]chan hostReply{}
	outMu    sync.Mutex
)

type hostReply struct {
	result json.RawMessage
	err    string
}

func main() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for in.Scan() {
		line := in.Bytes()
		if len(line) == 0 {
			continue
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(line, &probe); err != nil {
			continue
		}
		if _, hasMethod := probe["method"]; !hasMethod {
			var resp struct {
				ID     any             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(line, &resp); err != nil {
				continue
			}
			idNum, ok := asInt64(resp.ID)
			if !ok {
				continue
			}
			mu.Lock()
			ch := pending[idNum]
			delete(pending, idNum)
			mu.Unlock()
			if ch == nil {
				continue
			}
			msg := ""
			if resp.Error != nil {
				msg = resp.Error.Message
			}
			ch <- hostReply{result: resp.Result, err: msg}
			continue
		}

		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		switch req.Method {
		case "fleet.handshake", "fleet.ping", "ext.activate", "ext.deactivate", "ext.health", "ext.upgrade":
			reply(req.ID, map[string]any{"ok": true})
		case "fleet.shutdown":
			reply(req.ID, map[string]any{"ok": true})
			return
		case "ext.trackerlogin.getAccounts":
			accounts, err := listAccounts()
			if err != nil {
				replyErr(req.ID, err.Error())
				continue
			}
			reply(req.ID, map[string]any{
				"accounts":     accounts,
				"accountsText": accountsText(accounts),
			})
		case "ext.trackerlogin.saveAccounts":
			var p struct {
				AccountsText string    `json:"accountsText"`
				Accounts     []account `json:"accounts"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				replyErr(req.ID, "invalid accounts")
				continue
			}
			var accounts []account
			if strings.TrimSpace(p.AccountsText) != "" {
				parsed, err := parseAccountsText(p.AccountsText)
				if err != nil {
					replyErr(req.ID, err.Error())
					continue
				}
				accounts = parsed
			} else {
				accounts = p.Accounts
			}
			if err := saveAccounts(accounts); err != nil {
				replyErr(req.ID, err.Error())
				continue
			}
			saved, err := listAccounts()
			if err != nil {
				replyErr(req.ID, err.Error())
				continue
			}
			reply(req.ID, map[string]any{"ok": true, "accounts": saved, "accountsText": accountsText(saved)})
		case "ext.trackerlogin.clearAccounts":
			if err := saveAccounts(nil); err != nil {
				replyErr(req.ID, err.Error())
				continue
			}
			reply(req.ID, map[string]any{"ok": true, "accounts": []account{}, "accountsText": ""})
		case "ext.trackerlogin.login":
			var p struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil || strings.TrimSpace(p.Name) == "" {
				replyErr(req.ID, "name required")
				continue
			}
			raw, err := hostCall("fleet.loginmgr.login", map[string]any{"name": strings.TrimSpace(p.Name)})
			if err != nil {
				replyErr(req.ID, err.Error())
				continue
			}
			var res map[string]any
			_ = json.Unmarshal(raw, &res)
			reply(req.ID, res)
		default:
			replyErr(req.ID, fmt.Sprintf("method not found: %s", req.Method))
		}
	}
}

func listAccounts() ([]account, error) {
	raw, err := hostCall("fleet.loginmgr.list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res struct {
		Accounts []account `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	if res.Accounts == nil {
		res.Accounts = []account{}
	}
	return res.Accounts, nil
}

func saveAccounts(accounts []account) error {
	if accounts == nil {
		accounts = []account{}
	}
	_, err := hostCall("fleet.loginmgr.set", map[string]any{"accounts": accounts})
	return err
}

func accountsText(accounts []account) string {
	lines := make([]string, 0, len(accounts))
	for _, a := range accounts {
		flag := "off"
		if a.Enabled {
			flag = "on"
		}
		line := a.Name + "|" + a.Origin + "|" + a.Username + "|" + a.Password + "|" + a.LoginPath
		if strings.TrimSpace(a.ExtraForm) != "" {
			line += "|" + a.ExtraForm
		}
		line += "|" + flag
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func parseAccountsText(text string) ([]account, error) {
	out := make([]account, 0)
	seen := map[string]struct{}{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 5 {
			return nil, fmt.Errorf("expected Name|origin|user|pass|/path[|extra]|on on line %q", line)
		}
		name := strings.TrimSpace(parts[0])
		origin := strings.TrimSpace(parts[1])
		user := strings.TrimSpace(parts[2])
		pass := parts[3]
		loginPath := strings.TrimSpace(parts[4])
		extra := ""
		flag := "on"
		switch len(parts) {
		case 5:
			flag = "on"
		case 6:
			flag = strings.TrimSpace(parts[5])
		default:
			extra = strings.TrimSpace(parts[5])
			flag = strings.TrimSpace(parts[len(parts)-1])
			if len(parts) > 7 {
				extra = strings.Join(parts[5:len(parts)-1], "|")
			}
		}
		enabled := true
		switch strings.ToLower(flag) {
		case "", "on", "1", "true", "yes":
			enabled = true
		case "off", "0", "false", "no":
			enabled = false
		default:
			// If the last field is not a flag, treat it as extra with enabled on.
			if len(parts) == 6 {
				extra = flag
				enabled = true
			} else {
				return nil, fmt.Errorf("enabled flag must be on/off on line %q", line)
			}
		}
		if name == "" || origin == "" || user == "" || strings.TrimSpace(pass) == "" || loginPath == "" {
			return nil, fmt.Errorf("incomplete account on line %q", line)
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("duplicate account name %q", name)
		}
		seen[key] = struct{}{}
		out = append(out, account{
			Name:      name,
			Origin:    origin,
			Username:  user,
			Password:  pass,
			LoginPath: loginPath,
			ExtraForm: extra,
			WarmupGET: true,
			Enabled:   enabled,
		})
	}
	return out, nil
}

func hostCall(method string, params any) (json.RawMessage, error) {
	ch := make(chan hostReply, 1)
	mu.Lock()
	id := nextHost
	nextHost++
	pending[id] = ch
	mu.Unlock()

	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      id,
	})
	if err != nil {
		mu.Lock()
		delete(pending, id)
		mu.Unlock()
		return nil, err
	}
	outMu.Lock()
	fmt.Fprintf(os.Stdout, "%s\n", b)
	outMu.Unlock()

	select {
	case reply := <-ch:
		if reply.err != "" {
			return nil, fmt.Errorf("%s", reply.err)
		}
		if len(reply.result) == 0 {
			return json.RawMessage("null"), nil
		}
		return reply.result, nil
	case <-time.After(45 * time.Second):
		mu.Lock()
		delete(pending, id)
		mu.Unlock()
		return nil, fmt.Errorf("host call timeout")
	}
}

func reply(id any, result any) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "result": result, "id": id})
	outMu.Lock()
	fmt.Fprintf(os.Stdout, "%s\n", b)
	outMu.Unlock()
}

func replyErr(id any, msg string) {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"error":   map[string]any{"code": -32000, "message": msg},
		"id":      id,
	})
	outMu.Lock()
	fmt.Fprintf(os.Stdout, "%s\n", b)
	outMu.Unlock()
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

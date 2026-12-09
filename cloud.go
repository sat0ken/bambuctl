package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"
)

// bambuctl login signs in to a Bambu Lab account, the one MakerWorld uses,
// and keeps the token it gets (never the password). The API is the one
// Bambu Studio and Home Assistant's Bambu Lab integration use; it is not
// documented, so it may change.

// cloudURLs are Bambu Lab's account services; tests point them at a fake.
var cloudURLs = struct{ API, Web string }{
	API: "https://api.bambulab.com",
	Web: "https://bambulab.com",
}

var cloudClient = &http.Client{Timeout: 30 * time.Second}

// cloudToken is what bambuctl login keeps.
type cloudToken struct {
	Account     string    `json:"account"`
	AccessToken string    `json:"access_token"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
}

// tokenPath is where the token is kept: next to the default config file.
func tokenPath() string {
	return filepath.Join(filepath.Dir(defaultConfigPath()), "bambu-account.json")
}

func saveToken(t cloudToken) error {
	p := tokenPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(t, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

var errNotLoggedIn = errors.New("Bambu Lab のアカウントにログインしていません。bambuctl login を実行してください")

// loadToken returns the kept token; BAMBU_CLOUD_TOKEN, if set, comes first.
func loadToken() (cloudToken, error) {
	if t := os.Getenv("BAMBU_CLOUD_TOKEN"); t != "" {
		return cloudToken{AccessToken: t}, nil
	}
	b, err := os.ReadFile(tokenPath())
	if errors.Is(err, os.ErrNotExist) {
		return cloudToken{}, errNotLoggedIn
	} else if err != nil {
		return cloudToken{}, err
	}
	var t cloudToken
	if err := json.Unmarshal(b, &t); err != nil || t.AccessToken == "" {
		return cloudToken{}, fmt.Errorf("%s が壊れています。bambuctl login をやり直してください", tokenPath())
	}
	if !t.ExpiresAt.IsZero() && time.Now().After(t.ExpiresAt) {
		return cloudToken{}, fmt.Errorf("Bambu Lab のアカウントのログインの期限が切れました(%s)。bambuctl login をやり直してください", t.ExpiresAt.Local().Format("2006-01-02"))
	}
	return t, nil
}

// loginReply is the account service's answer to a login.
type loginReply struct {
	AccessToken string `json:"accessToken"`
	ExpiresIn   int64  `json:"expiresIn"`
	LoginType   string `json:"loginType"` // "", "verifyCode" (code by mail), "tfa" (authenticator app)
	TFAKey      string `json:"tfaKey"`
	Message     string `json:"message"`
	Error       string `json:"error"`
}

func cloudPost(ctx context.Context, url string, body any, v any) (*http.Response, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "bambuctl/"+buildVersion())
	resp, err := cloudClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp, err
	}
	debugf("%s: %s", url, resp.Status) // not the body: it holds the token
	if v != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, v); err != nil && resp.StatusCode == http.StatusOK {
			return resp, fmt.Errorf("%s の答えを読めません: %w", url, err)
		}
	}
	return resp, nil
}

// cloudPrompt asks the person at the terminal; secret hides what they type.
type cloudPrompt func(question string, secret bool) (string, error)

func terminalPrompt(in *bufio.Reader) cloudPrompt {
	return func(q string, secret bool) (string, error) {
		fmt.Fprint(os.Stderr, q)
		if secret && term.IsTerminal(int(os.Stdin.Fd())) {
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			return strings.TrimSpace(string(b)), err
		}
		s, err := in.ReadString('\n')
		if err != nil && s == "" {
			return "", err
		}
		return strings.TrimSpace(s), nil
	}
}

// cloudLogin signs in with an e-mail address and password, asking for the
// code Bambu Lab mails, or the authenticator app's code, when it wants one.
func cloudLogin(ctx context.Context, account, password string, ask cloudPrompt) (cloudToken, error) {
	tok := cloudToken{Account: account}
	var r loginReply
	resp, err := cloudPost(ctx, cloudURLs.API+"/v1/user-service/user/login", map[string]string{"account": account, "password": password, "apiError": ""}, &r)
	if err != nil {
		return tok, fmt.Errorf("Bambu Lab にログインできません: %w", err)
	}
	switch {
	case resp.StatusCode != http.StatusOK:
		return tok, fmt.Errorf("Bambu Lab にログインできません: %s %s", resp.Status, firstNonEmpty(r.Message, r.Error))
	case r.LoginType == "verifyCode":
		// A new device: Bambu Lab mails a code.
		if _, err := cloudPost(ctx, cloudURLs.API+"/v1/user-service/user/sendemail/code", map[string]string{"email": account, "type": "codeLogin"}, nil); err != nil {
			return tok, fmt.Errorf("確認コードのメールを頼めません: %w", err)
		}
		code, err := ask(account+" に届いた確認コード: ", false)
		if err != nil {
			return tok, err
		}
		r = loginReply{}
		if resp, err = cloudPost(ctx, cloudURLs.API+"/v1/user-service/user/login", map[string]string{"account": account, "code": code}, &r); err != nil {
			return tok, fmt.Errorf("Bambu Lab にログインできません: %w", err)
		}
		if resp.StatusCode != http.StatusOK || r.AccessToken == "" {
			return tok, fmt.Errorf("確認コードが違うか、期限が切れています: %s %s", resp.Status, firstNonEmpty(r.Message, r.Error))
		}
	case r.LoginType == "tfa":
		code, err := ask("認証アプリのコード: ", false)
		if err != nil {
			return tok, err
		}
		resp, err := cloudPost(ctx, cloudURLs.Web+"/api/sign-in/tfa", map[string]string{"tfaKey": r.TFAKey, "tfaCode": code}, nil)
		if err != nil {
			return tok, fmt.Errorf("Bambu Lab にログインできません: %w", err)
		}
		r = loginReply{}
		for _, c := range resp.Cookies() {
			if c.Name == "token" {
				r.AccessToken = c.Value
			}
		}
		if resp.StatusCode != http.StatusOK || r.AccessToken == "" {
			return tok, fmt.Errorf("認証アプリのコードが違います: %s", resp.Status)
		}
	case r.AccessToken == "":
		return tok, fmt.Errorf("Bambu Lab がトークンを返しませんでした(loginType %q)", r.LoginType)
	}
	tok.AccessToken = r.AccessToken
	if r.ExpiresIn > 0 {
		tok.ExpiresAt = time.Now().Add(time.Duration(r.ExpiresIn) * time.Second).Truncate(time.Second)
	}
	return tok, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func runLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	account := fs.String("account", "", "Bambu Lab のアカウント(メールアドレス)")
	logout := fs.Bool("logout", false, "保存したトークンを消す")
	fs.BoolVar(&verbose, "v", false, "通信の詳細を表示する")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *logout {
		if err := os.Remove(tokenPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		logf("ログアウトしました(%s を消しました)", tokenPath())
		return nil
	}
	ask := terminalPrompt(bufio.NewReader(os.Stdin))
	if *account == "" {
		a, err := ask("Bambu Lab のアカウント(メールアドレス): ", false)
		if err != nil {
			return err
		}
		*account = a
	}
	password, err := ask("パスワード: ", true)
	if err != nil {
		return err
	}
	if *account == "" || password == "" {
		return errors.New("アカウントとパスワードを入れてください")
	}
	tok, err := cloudLogin(context.Background(), *account, password, ask)
	if err != nil {
		return err
	}
	if err := saveToken(tok); err != nil {
		return err
	}
	msg := fmt.Sprintf("ログインしました。トークンを %s に保存しました(パスワードは保存していません)", tokenPath())
	if !tok.ExpiresAt.IsZero() {
		msg += fmt.Sprintf("。%s まで使えます", tok.ExpiresAt.Local().Format("2006-01-02"))
	}
	logf("%s", msg)
	return nil
}

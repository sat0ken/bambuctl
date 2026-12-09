package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeCloud stands in for Bambu Lab's account services.
func fakeCloud(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := cloudURLs
	cloudURLs.API, cloudURLs.Web = srv.URL, srv.URL
	t.Cleanup(func() { cloudURLs = old })
}

func readBody(t *testing.T, r *http.Request) map[string]string {
	t.Helper()
	var m map[string]string
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Errorf("%s: %v", r.URL.Path, err)
	}
	return m
}

func noPrompt(t *testing.T) cloudPrompt {
	return func(q string, _ bool) (string, error) {
		t.Errorf("unexpected prompt %q", q)
		return "", errors.New("no prompt")
	}
}

func answer(code string, asked *[]string) cloudPrompt {
	return func(q string, _ bool) (string, error) {
		*asked = append(*asked, q)
		return code, nil
	}
}

func TestCloudLoginPassword(t *testing.T) {
	fakeCloud(t, func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		if r.URL.Path != "/v1/user-service/user/login" || b["account"] != "a@example.com" || b["password"] != "pw" {
			t.Errorf("%s %v", r.URL.Path, b)
		}
		w.Write([]byte(`{"accessToken":"TOK","expiresIn":7776000,"loginType":""}`))
	})
	tok, err := cloudLogin(context.Background(), "a@example.com", "pw", noPrompt(t))
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "TOK" || tok.Account != "a@example.com" {
		t.Errorf("%+v", tok)
	}
	if d := time.Until(tok.ExpiresAt); d < 89*24*time.Hour || d > 91*24*time.Hour {
		t.Errorf("expires in %v", d)
	}
}

func TestCloudLoginVerifyCode(t *testing.T) {
	var mailed bool
	fakeCloud(t, func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		switch {
		case r.URL.Path == "/v1/user-service/user/sendemail/code":
			if b["email"] != "a@example.com" || b["type"] != "codeLogin" {
				t.Errorf("sendemail %v", b)
			}
			mailed = true
		case b["password"] == "pw":
			w.Write([]byte(`{"accessToken":"","loginType":"verifyCode"}`))
		case b["code"] == "123456" && mailed:
			w.Write([]byte(`{"accessToken":"TOK2","expiresIn":60}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"message":"bad code"}`))
		}
	})
	var asked []string
	tok, err := cloudLogin(context.Background(), "a@example.com", "pw", answer("123456", &asked))
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "TOK2" || len(asked) != 1 || !strings.Contains(asked[0], "確認コード") {
		t.Errorf("%+v %q", tok, asked)
	}

	mailed = false
	asked = nil
	_, err = cloudLogin(context.Background(), "a@example.com", "pw", answer("000000", &asked))
	if err == nil || !strings.Contains(err.Error(), "確認コードが違う") || !strings.Contains(err.Error(), "bad code") {
		t.Errorf("wrong code: %v", err)
	}
}

func TestCloudLoginTFA(t *testing.T) {
	fakeCloud(t, func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		switch r.URL.Path {
		case "/v1/user-service/user/login":
			w.Write([]byte(`{"loginType":"tfa","tfaKey":"KEY"}`))
		case "/api/sign-in/tfa":
			if b["tfaKey"] != "KEY" {
				t.Errorf("tfa %v", b)
			}
			if b["tfaCode"] == "654321" {
				http.SetCookie(w, &http.Cookie{Name: "token", Value: "TOK3"})
				w.Write([]byte(`{}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	var asked []string
	tok, err := cloudLogin(context.Background(), "a@example.com", "pw", answer("654321", &asked))
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "TOK3" || !tok.ExpiresAt.IsZero() || len(asked) != 1 || !strings.Contains(asked[0], "認証アプリ") {
		t.Errorf("%+v %q", tok, asked)
	}
	if _, err := cloudLogin(context.Background(), "a@example.com", "pw", answer("1", &asked)); err == nil || !strings.Contains(err.Error(), "認証アプリのコードが違います") {
		t.Errorf("wrong code: %v", err)
	}
}

func TestCloudLoginRefused(t *testing.T) {
	fakeCloud(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"Incorrect password"}`))
	})
	_, err := cloudLogin(context.Background(), "a@example.com", "bad", noPrompt(t))
	if err == nil || !strings.Contains(err.Error(), "Incorrect password") {
		t.Errorf("%v", err)
	}

	fakeCloud(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"loginType":"somethingNew"}`))
	})
	_, err = cloudLogin(context.Background(), "a@example.com", "pw", noPrompt(t))
	if err == nil || !strings.Contains(err.Error(), "somethingNew") {
		t.Errorf("%v", err)
	}
}

func TestToken(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("BAMBU_CLOUD_TOKEN", "")
	if _, err := loadToken(); !errors.Is(err, errNotLoggedIn) {
		t.Fatalf("no token: %v", err)
	}
	want := cloudToken{Account: "a@example.com", AccessToken: "TOK", ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Second)}
	if err := saveToken(want); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(tokenPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi.Mode(), err)
	}
	got, err := loadToken()
	if err != nil || got.AccessToken != want.AccessToken || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatalf("%+v %v", got, err)
	}

	t.Setenv("BAMBU_CLOUD_TOKEN", "ENV")
	if got, err := loadToken(); err != nil || got.AccessToken != "ENV" {
		t.Errorf("env: %+v %v", got, err)
	}
	t.Setenv("BAMBU_CLOUD_TOKEN", "")

	want.ExpiresAt = time.Now().Add(-time.Hour)
	saveToken(want)
	if _, err := loadToken(); err == nil || !strings.Contains(err.Error(), "期限が切れました") {
		t.Errorf("expired: %v", err)
	}

	os.WriteFile(tokenPath(), []byte("{"), 0o600)
	if _, err := loadToken(); err == nil || !strings.Contains(err.Error(), "壊れています") {
		t.Errorf("broken: %v", err)
	}

	if err := runLogin([]string{"-logout"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tokenPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("token left after logout: %v", err)
	}
}

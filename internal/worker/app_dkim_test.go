package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
)

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func testMessage() string {
	return BuildRFC822(&EmailMessage{
		Email: "x@aboutmy.email", FromName: "Brand", FromEmail: "hello@em.example.com", ReplyTo: "r@em.example.com",
		Subject: "S", HTMLContent: "<p>hi</p>", TextContent: "hi",
		Headers: map[string]string{
			"List-Unsubscribe":      "<mailto:u@em.example.com>, <https://t.em.example.com/u/1>",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		},
	}, "id@em.example.com", "=_b")
}

func signerWith(secrets map[string]string) *appDKIMSigner {
	return &appDKIMSigner{cache: map[string]*dkimKey{}, ttl: time.Minute,
		get: func(_ context.Context, name string) (string, error) {
			if v, ok := secrets[name]; ok {
				return v, nil
			}
			return "", errors.New("ResourceNotFoundException")
		}}
}

func verify(t *testing.T, signed string, pub *rsa.PublicKey, selector string) *dkim.Verification {
	t.Helper()
	der, _ := x509.MarshalPKIXPublicKey(pub)
	txt := "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(der)
	vs, err := dkim.VerifyWithOptions(strings.NewReader(signed), &dkim.VerifyOptions{
		LookupTXT: func(name string) ([]string, error) {
			if name != selector+"._domainkey.em.example.com" {
				return nil, errors.New("no such record " + name)
			}
			return []string{txt}, nil
		}})
	if err != nil || len(vs) != 1 {
		t.Fatalf("verify: %v (%d signatures)", err, len(vs))
	}
	if vs[0].Err != nil {
		t.Fatalf("signature does not verify: %v", vs[0].Err)
	}
	return vs[0]
}

func TestAppDKIM_SignsListHeadersAndVerifies(t *testing.T) {
	k, p := testKey(t)
	j, _ := json.Marshal(map[string]string{"selector": "jv1", "private_key": p})
	s := signerWith(map[string]string{"jarvis/dkim/em.example.com": string(j)})
	signed := s.sign(context.Background(), testMessage(), "hello@em.example.com")
	v := verify(t, signed, &k.PublicKey, "jv1")
	if v.Domain != "em.example.com" {
		t.Errorf("d=%s", v.Domain)
	}
	h := map[string]bool{}
	for _, x := range v.HeaderKeys {
		h[strings.ToLower(x)] = true
	}
	for _, want := range []string{"from", "list-unsubscribe", "list-unsubscribe-post", "date", "message-id"} {
		if !h[want] {
			t.Errorf("h= missing %s: %v", want, v.HeaderKeys)
		}
	}
}

// A box that adds its own signature and trace headers afterwards must not break ours.
func TestAppDKIM_SurvivesBoxPrependingHeaders(t *testing.T) {
	k, p := testKey(t)
	j, _ := json.Marshal(map[string]string{"selector": "jv1", "private_key": p})
	s := signerWith(map[string]string{"jarvis/dkim/em.example.com": string(j)})
	signed := s.sign(context.Background(), testMessage(), "hello@em.example.com")
	boxed := "DKIM-Signature: v=1; a=rsa-sha256; d=em.example.com; s=dkim; h=from; bh=x; b=y\r\nReceived: from box\r\n" + signed
	vs, _ := dkim.VerifyWithOptions(strings.NewReader(boxed), &dkim.VerifyOptions{LookupTXT: func(string) ([]string, error) {
		der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
		return []string{"v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(der)}, nil
	}})
	ok := false
	for _, v := range vs {
		if v.Err == nil {
			ok = true
		}
	}
	if !ok {
		t.Fatal("the app signature no longer verifies once the box prepends headers")
	}
}

// Kumo keys are never used: Kumo re-renders after injection, so a pre-injection signature cannot verify.
func TestAppDKIM_IgnoresKumoKeys(t *testing.T) {
	_, p := testKey(t)
	msg := testMessage()
	if got := signerWith(map[string]string{"kumo/dkim/em.example.com": p}).sign(context.Background(), msg, "hello@em.example.com"); got != msg {
		t.Error("signed with a kumo/dkim key")
	}
}

func TestAppDKIM_NoKeyOrBadKeyLeavesMessageUnchanged(t *testing.T) {
	msg := testMessage()
	if got := signerWith(nil).sign(context.Background(), msg, "hello@em.example.com"); got != msg {
		t.Error("no key: message changed")
	}
	bad := signerWith(map[string]string{"kumo/dkim/em.example.com": "not a key"})
	if got := bad.sign(context.Background(), msg, "hello@em.example.com"); got != msg {
		t.Error("bad key: message changed")
	}
}

func TestAppDKIM_KillSwitch(t *testing.T) {
	t.Setenv("APP_DKIM_SIGN", "off")
	msg := testMessage()
	if got := AppDKIMSign(context.Background(), msg, "hello@em.example.com"); got != msg {
		t.Error("APP_DKIM_SIGN=off must leave the message unchanged")
	}
}

func TestAppDKIM_NegativeCacheAvoidsRepeatLookups(t *testing.T) {
	calls := 0
	s := &appDKIMSigner{cache: map[string]*dkimKey{}, ttl: time.Minute, get: func(context.Context, string) (string, error) {
		calls++
		return "", errors.New("nf")
	}}
	for i := 0; i < 5; i++ {
		s.sign(context.Background(), testMessage(), "hello@em.example.com")
	}
	if calls != 1 { // jarvis/ once
		t.Errorf("secret lookups = %d, want 1", calls)
	}
	_ = bytes.MinRead
}

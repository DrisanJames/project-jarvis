package worker

// App-side DKIM: the platform signs each HTTP-injected message (PMTA bridge / KumoMTA) with an ALIGNED key whose
// h= covers List-Unsubscribe and List-Unsubscribe-Post (RFC 8058 §4). Yahoo and Gmail honour one-click only when an
// aligned DKIM signature covers both headers; the boxes' own signers did not (aboutmy.email 8/9 on PMTA A/B and
// Colo 2/3, 2026-12-08). The box still adds its own signature; DMARC passes when ANY aligned signature verifies,
// so a missing or failed app signature can never cost delivery — it only adds coverage.
//
// Keys come from Secrets Manager, never the DB:
//   jarvis/dkim/<domain>  JSON {"selector": "...", "private_key": "<PEM>"}   (keys the platform minted)
// A domain without the secret is sent unchanged. Kill switch: APP_DKIM_SIGN=off.
//
// NOT for Kumo: KumoMTA's HTTP inject re-renders every message (re-encodes each MIME part, re-quotes parameters),
// so a signature made before injection fails "body hash did not verify" (aboutmy.email 2bb72f02, Colo 2,
// 2026-12-08). Kumo boxes must sign the list headers themselves (dkim_data.toml [base].headers). Keys are minted
// only for PMTA domains (agents/jobs/app_dkim_keys.py), and Kumo-routed sends skip the signer.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/ignite/sparkpost-monitor/internal/engine"
)

// appDKIMHeaders is the signed set, in order; only headers present in the message are listed (signing an absent
// header would break the signature if a later hop adds one).
var appDKIMHeaders = []string{"From", "To", "Subject", "Date", "Message-ID", "MIME-Version", "Content-Type",
	"Reply-To", "List-Unsubscribe", "List-Unsubscribe-Post"}

type dkimKey struct {
	selector string
	signer   crypto.Signer
	fetched  time.Time
}

type secretGetter func(ctx context.Context, name string) (string, error)

type appDKIMSigner struct {
	mu    sync.Mutex
	cache map[string]*dkimKey // signer == nil: negative entry
	get   secretGetter
	ttl   time.Duration
}

var (
	appDKIMOnce sync.Once
	appDKIM     *appDKIMSigner
)

func defaultAppDKIM() *appDKIMSigner {
	appDKIMOnce.Do(func() {
		var client *secretsmanager.Client
		var initErr error
		var initOnce sync.Once
		appDKIM = &appDKIMSigner{cache: map[string]*dkimKey{}, ttl: 30 * time.Minute,
			get: func(ctx context.Context, name string) (string, error) {
				initOnce.Do(func() {
					cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion("us-west-2"))
					if err != nil {
						initErr = err
						return
					}
					client = secretsmanager.NewFromConfig(cfg)
				})
				if initErr != nil {
					return "", initErr
				}
				out, err := client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &name})
				if err != nil {
					return "", err
				}
				if out.SecretString == nil {
					return "", errors.New("empty secret")
				}
				return *out.SecretString, nil
			}}
	})
	return appDKIM
}

// AppDKIMSign returns content with an aligned DKIM-Signature prepended, or content unchanged when signing is off,
// no key exists for the From domain, or anything fails (logged).
func AppDKIMSign(ctx context.Context, content, fromEmail string) string {
	if strings.EqualFold(os.Getenv("APP_DKIM_SIGN"), "off") {
		return content
	}
	return defaultAppDKIM().sign(ctx, content, fromEmail)
}

// AppDKIMSignRouted is AppDKIMSign for a PMTA injection whose VMTA/pool is known. It returns content unchanged
// when that route relays to AWS SES (engine.IsPMTARelayedToSES — the same "ses" pool/VMTA rule the accounting
// ingest uses): SES replaces Message-ID, which is in h=, so the signature cannot verify downstream, and SES
// declines to insert its open/click tracking into pre-signed mail. SES signs with the identity's Easy DKIM
// (d=em.<apex>), which carries DMARC. Direct PMTA lanes (mta-*, nx/mk pools) keep the app signature.
func AppDKIMSignRouted(ctx context.Context, content, fromEmail, vmta string) string {
	if engine.IsPMTARelayedToSES(engine.AccountingRecord{VMTA: vmta}) {
		return content
	}
	return AppDKIMSign(ctx, content, fromEmail)
}

// SetAppDKIMSecretsForTest swaps the process signer for one that reads keys from secrets (name -> JSON) and
// returns the restore func. Tests only — other packages (internal/api's test-send path) cannot reach the
// unexported signer.
func SetAppDKIMSecretsForTest(secrets map[string]string) (restore func()) {
	defaultAppDKIM()
	prev := appDKIM
	appDKIM = &appDKIMSigner{cache: map[string]*dkimKey{}, ttl: time.Minute,
		get: func(_ context.Context, name string) (string, error) {
			if v, ok := secrets[name]; ok {
				return v, nil
			}
			return "", errors.New("ResourceNotFoundException")
		}}
	return func() { appDKIM = prev }
}

func (s *appDKIMSigner) sign(ctx context.Context, content, fromEmail string) string {
	at := strings.LastIndex(fromEmail, "@")
	if at < 0 {
		return content
	}
	domain := strings.ToLower(strings.TrimSpace(fromEmail[at+1:]))
	k := s.key(ctx, domain)
	if k == nil {
		return content
	}
	headerEnd := strings.Index(content, "\r\n\r\n")
	if headerEnd < 0 {
		return content
	}
	present := map[string]bool{}
	for _, ln := range strings.Split(content[:headerEnd], "\r\n") {
		if i := strings.Index(ln, ":"); i > 0 && ln[0] != ' ' && ln[0] != '\t' {
			present[strings.ToLower(ln[:i])] = true
		}
	}
	var keys []string
	for _, h := range appDKIMHeaders {
		if present[strings.ToLower(h)] {
			keys = append(keys, h)
		}
	}
	var out bytes.Buffer
	err := dkim.Sign(&out, strings.NewReader(content), &dkim.SignOptions{
		Domain: domain, Selector: k.selector, Signer: k.signer,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed, BodyCanonicalization: dkim.CanonicalizationRelaxed,
		HeaderKeys: keys,
	})
	if err != nil {
		log.Printf("[AppDKIM] sign %s: %v", domain, err)
		return content
	}
	return out.String()
}

func (s *appDKIMSigner) key(ctx context.Context, domain string) *dkimKey {
	s.mu.Lock()
	k, ok := s.cache[domain]
	s.mu.Unlock()
	if !ok || time.Since(k.fetched) >= s.ttl {
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		k = s.load(lctx, domain)
		cancel()
		if k == nil {
			k = &dkimKey{fetched: time.Now()} // negative entry: no key for this domain, re-checked after ttl
		}
		s.mu.Lock()
		s.cache[domain] = k
		s.mu.Unlock()
	}
	if k.signer == nil {
		return nil
	}
	return k
}

func (s *appDKIMSigner) load(ctx context.Context, domain string) *dkimKey {
	if v, err := s.get(ctx, "jarvis/dkim/"+domain); err == nil {
		var j struct {
			Selector   string `json:"selector"`
			PrivateKey string `json:"private_key"`
		}
		if json.Unmarshal([]byte(v), &j) == nil && j.Selector != "" {
			if sg, err := parseDKIMKey(j.PrivateKey); err == nil {
				return &dkimKey{selector: j.Selector, signer: sg, fetched: time.Now()}
			} else {
				log.Printf("[AppDKIM] jarvis/dkim/%s: %v", domain, err)
			}
		}
	}
	return nil
}

func parseDKIMKey(p string) (crypto.Signer, error) {
	b, _ := pem.Decode([]byte(strings.TrimSpace(p)))
	if b == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	if rk, ok := k.(*rsa.PrivateKey); ok {
		return rk, nil
	}
	if sg, ok := k.(crypto.Signer); ok {
		return sg, nil
	}
	return nil, fmt.Errorf("unsupported key type %T", k)
}

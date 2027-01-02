package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"
)

func setupInviteJWTTest(t *testing.T) {
	t.Helper()
	prevConfig := conf()
	setConf(&Config{})
	conf().Server.BaseURL = "https://dansal.example.com"
	conf().Server.InviteSigningKeyPath = filepath.Join(t.TempDir(), "invite_signing_key.pem")
	t.Cleanup(func() { setConf(prevConfig) })

	if err := loadOrGenerateInviteSigningKey(); err != nil {
		t.Fatalf("loadOrGenerateInviteSigningKey: %v", err)
	}
}

func TestInviteJWTRoundTrip(t *testing.T) {
	setupInviteJWTTest(t)

	orgID := 42
	token, err := signInviteJWT(RolePublisher, &orgID, inviteTokenType(RolePublisher), time.Now().Add(30*time.Minute))
	if err != nil {
		t.Fatalf("signInviteJWT: %v", err)
	}

	claims, err := verifyInviteJWT(token, inviteTokenType(RolePublisher))
	if err != nil {
		t.Fatalf("verifyInviteJWT: %v", err)
	}
	if claims.OrgID == nil || *claims.OrgID != orgID {
		t.Errorf("claims.OrgID = %v, want %d", claims.OrgID, orgID)
	}
}

func TestInviteJWTRejectsWrongTokenType(t *testing.T) {
	setupInviteJWTTest(t)

	orgID := 1
	token, err := signInviteJWT(RolePublisher, &orgID, inviteTokenType(RolePublisher), time.Now().Add(30*time.Minute))
	if err != nil {
		t.Fatalf("signInviteJWT: %v", err)
	}
	if _, err := verifyInviteJWT(token, inviteTokenType(RoleUser)); err == nil {
		t.Error("verifyInviteJWT should reject a token presented for the wrong token_type")
	}
}

func TestInviteJWTRejectsExpired(t *testing.T) {
	setupInviteJWTTest(t)

	orgID := 1
	token, err := signInviteJWT(RolePublisher, &orgID, inviteTokenType(RolePublisher), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("signInviteJWT: %v", err)
	}
	if _, err := verifyInviteJWT(token, inviteTokenType(RolePublisher)); err == nil {
		t.Error("verifyInviteJWT should reject an expired token")
	}
}

func TestInviteJWKSContainsCurrentKey(t *testing.T) {
	setupInviteJWTTest(t)

	jwks := inviteJWKS()
	keys, ok := jwks["keys"].([]map[string]any)
	if !ok || len(keys) != 1 {
		t.Fatalf("inviteJWKS() = %v, want one key", jwks)
	}
	if keys[0]["kid"] != inviteSigningKeyID {
		t.Errorf("jwks kid = %v, want %v", keys[0]["kid"], inviteSigningKeyID)
	}
}

// #2416: the coordinates come from PublicKey.Bytes now; they must equal the
// old big.Int encoding, or kid and the published JWKS would change.
func TestInviteKeyXYMatchesBigIntEncoding(t *testing.T) {
	for range 20 {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub := &key.PublicKey
		x, y := inviteKeyXY(pub)
		//lint:ignore SA1019 the old encoding is what this test compares against
		wantX, wantY := pub.X.FillBytes(make([]byte, 32)), pub.Y.FillBytes(make([]byte, 32))
		if !bytes.Equal(x, wantX) || !bytes.Equal(y, wantY) {
			t.Fatalf("x/y differ from the big.Int encoding")
		}
	}
}

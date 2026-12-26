package agentauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeJWKSFile(t *testing.T, pub ed25519.PublicKey) string {
	t.Helper()
	jwks := map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": "k1", "use": "sig",
		"x": base64.RawURLEncoding.EncodeToString(pub),
	}}}
	data, err := json.Marshal(jwks)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func signJWT(t *testing.T, priv ed25519.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": "EdDSA", "kid": "k1", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	return signed + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(signed)))
}

func TestCloudAttestation(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwksPath := writeJWKSFile(t, pub)
	now := time.Unix(1700000000, 0)
	claims := func(sub string) map[string]any {
		return map[string]any{
			"iss": "https://oidc.example.com",
			"sub": sub,
			"aud": "smokeping-agent",
			"exp": now.Add(time.Hour).Unix(),
			"nbf": now.Add(-time.Minute).Unix(),
		}
	}
	verifier, err := NewAttestationVerifier(AttestationConfig{
		Mode: "cloud", Issuer: "https://oidc.example.com", Audience: "smokeping-agent",
		JWKSFile: jwksPath, SubjectTemplate: "instance:{agent_id}", Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := verifier.Verify(ctx, "cloud-agent", nil, signJWT(t, priv, claims("instance:cloud-agent"))); err != nil {
		t.Fatalf("valid cloud attestation rejected: %v", err)
	}
	if err := verifier.Verify(ctx, "cloud-agent", nil, signJWT(t, priv, claims("instance:other"))); err == nil {
		t.Fatal("cloud attestation accepted for another subject")
	}
	if err := verifier.Verify(ctx, "cloud-agent", nil, "not-a-jwt"); err == nil {
		t.Fatal("malformed cloud token accepted")
	}
	if _, err := NewAttestationVerifier(AttestationConfig{
		Mode: "cloud", Issuer: "https://oidc.example.com", Audience: "smokeping-agent", JWKSFile: jwksPath,
	}); err == nil {
		t.Fatal("cloud verifier without subject template must be rejected")
	}
}

func tpm2b(data []byte) []byte {
	out := make([]byte, 2+len(data))
	binary.BigEndian.PutUint16(out[:2], uint16(len(data)))
	copy(out[2:], data)
	return out
}

// buildTPMSAttest returns the marshalled TPMS_ATTEST and its TPM2B wrapper.
func buildTPMSAttest(t *testing.T, extraData []byte, pcrDigest []byte) (attest []byte, quoteBlob []byte) {
	t.Helper()
	var b []byte
	var tmp [8]byte
	binary.BigEndian.PutUint32(tmp[:4], tpmGeneratedMagic)
	b = append(b, tmp[:4]...)
	binary.BigEndian.PutUint16(tmp[:2], tpmStAttestQuote)
	b = append(b, tmp[:2]...)
	b = append(b, tpm2b(nil)...)           // qualifiedSigner
	b = append(b, tpm2b(extraData)...)     // extraData
	b = append(b, make([]byte, 17)...)     // TPMS_CLOCK_INFO
	b = append(b, make([]byte, 8)...)      // firmwareVersion
	binary.BigEndian.PutUint32(tmp[:4], 1) // one pcr selection
	b = append(b, tmp[:4]...)
	binary.BigEndian.PutUint16(tmp[:2], tpmAlgSHA256)
	b = append(b, tmp[:2]...)
	b = append(b, 3, 0x81, 0, 0)           // sizeofSelect, PCR 0 and 7
	binary.BigEndian.PutUint32(tmp[:4], 1) // one pcr digest
	b = append(b, tmp[:4]...)
	b = append(b, tpm2b(pcrDigest)...)
	return b, tpm2b(b)
}

func tpmSignatureRSA(t *testing.T, key *rsa.PrivateKey, attest []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(attest)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	var b []byte
	var tmp [2]byte
	binary.BigEndian.PutUint16(tmp[:], tpmAlgRSASSA)
	b = append(b, tmp[:]...)
	binary.BigEndian.PutUint16(tmp[:], tpmAlgSHA256)
	b = append(b, tmp[:]...)
	return append(b, tpm2b(sig)...)
}

func tpmSignatureECDSA(t *testing.T, key *ecdsa.PrivateKey, attest []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(attest)
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	rb := make([]byte, 32)
	sb := make([]byte, 32)
	r.FillBytes(rb)
	s.FillBytes(sb)
	var b []byte
	var tmp [2]byte
	binary.BigEndian.PutUint16(tmp[:], tpmAlgECDSA)
	b = append(b, tmp[:]...)
	binary.BigEndian.PutUint16(tmp[:], tpmAlgSHA256)
	b = append(b, tmp[:]...)
	b = append(b, tpm2b(rb)...)
	return append(b, tpm2b(sb)...)
}

func writePublicKeyPEM(t *testing.T, pub crypto.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	path := filepath.Join(t.TempDir(), "ak.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTPMAttestationRSAAndECDSA(t *testing.T) {
	agentKey, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pcrDigest := sha256.Sum256([]byte("pcr-state"))
	attest, quoteBlob := buildTPMSAttest(t, TPMQualifyingData("edge1", agentKey.Public()), pcrDigest[:])

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		pub     crypto.PublicKey
		sigFunc func() []byte
	}{
		"rsa":   {&rsaKey.PublicKey, func() []byte { return tpmSignatureRSA(t, rsaKey, attest) }},
		"ecdsa": {&ecKey.PublicKey, func() []byte { return tpmSignatureECDSA(t, ecKey, attest) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			verifier, err := NewAttestationVerifier(AttestationConfig{
				Mode:                  "tpm",
				TPMAKPublicKeyFile:    writePublicKeyPEM(t, tc.pub),
				TPMExpectedPCRDigests: []string{hex.EncodeToString(pcrDigest[:])},
			})
			if err != nil {
				t.Fatal(err)
			}
			tokenBytes, _ := json.Marshal(tpmAttestation{
				Quote:     base64.StdEncoding.EncodeToString(quoteBlob),
				Signature: base64.StdEncoding.EncodeToString(tc.sigFunc()),
			})
			token := string(tokenBytes)
			ctx := context.Background()
			if err := verifier.Verify(ctx, "edge1", agentKey.Public(), token); err != nil {
				t.Fatalf("valid TPM quote rejected: %v", err)
			}
			if err := verifier.Verify(ctx, "edge2", agentKey.Public(), token); err == nil {
				t.Fatal("TPM quote accepted for another agent")
			}
			otherKey, _ := GenerateKey()
			if err := verifier.Verify(ctx, "edge1", otherKey.Public(), token); err == nil {
				t.Fatal("TPM quote accepted for another agent key")
			}
			badSig, _ := json.Marshal(tpmAttestation{
				Quote:     base64.StdEncoding.EncodeToString(quoteBlob),
				Signature: base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 3}),
			})
			if err := verifier.Verify(ctx, "edge1", agentKey.Public(), string(badSig)); err == nil {
				t.Fatal("malformed TPM signature accepted")
			}
		})
	}
}

func TestTPMAttestationPCRAndKeyMismatch(t *testing.T) {
	agentKey, _ := GenerateKey()
	pcrDigest := sha256.Sum256([]byte("pcr-state"))
	attest, quoteBlob := buildTPMSAttest(t, TPMQualifyingData("edge1", agentKey.Public()), pcrDigest[:])
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tokenBytes, _ := json.Marshal(tpmAttestation{
		Quote:     base64.StdEncoding.EncodeToString(quoteBlob),
		Signature: base64.StdEncoding.EncodeToString(tpmSignatureRSA(t, rsaKey, attest)),
	})
	otherDigest := sha256.Sum256([]byte("other-state"))
	verifier, err := NewAttestationVerifier(AttestationConfig{
		Mode:                  "tpm",
		TPMAKPublicKeyFile:    writePublicKeyPEM(t, &rsaKey.PublicKey),
		TPMExpectedPCRDigests: []string{hex.EncodeToString(otherDigest[:])},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := verifier.Verify(context.Background(), "edge1", agentKey.Public(), string(tokenBytes)); err == nil {
		t.Fatal("TPM quote with unexpected PCR digest accepted")
	}
	if _, err := NewAttestationVerifier(AttestationConfig{Mode: "tpm", TPMAKPublicKeyFile: "/nonexistent/key.pem",
		TPMExpectedPCRDigests: []string{hex.EncodeToString(pcrDigest[:])}}); err == nil {
		t.Fatal("missing TPM AK key file accepted")
	}
}

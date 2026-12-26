package agentauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
)

const (
	tpmGeneratedMagic = 0xff544347
	tpmStAttestQuote  = 0x8018
	tpmAlgSHA256      = 0x000b
	tpmAlgRSASSA      = 0x0014
	tpmAlgECDSA       = 0x0018
	maxTPMQuoteBytes  = 16 << 10
)

// TPMQualifyingData is the quote extraData that binds a TPM quote to one agent
// identity and signing key. Agents pass its hex form to
// `tpm2_quote --qual-data` and the center recomputes it from the enrolled key.
func TPMQualifyingData(agentID string, pub ed25519.PublicKey) []byte {
	sum := sha256.Sum256([]byte("smokeping-agent-attest-v1:" + agentID + ":" + Fingerprint(pub)))
	return sum[:]
}

// TPMQualifyingDataHex renders TPMQualifyingData as lowercase hex.
func TPMQualifyingDataHex(agentID string, pub ed25519.PublicKey) string {
	return hex.EncodeToString(TPMQualifyingData(agentID, pub))
}

// CheckTPMQuoteBinding reports whether quoteBlob (a TPM2B_ATTEST produced by
// tpm2_quote) carries the qualifying data for agentID and publicKey. Operators
// can call it before writing agent.attestation_file; signature and PCR checks
// still happen on the center.
func CheckTPMQuoteBinding(agentID string, pub ed25519.PublicKey, quoteBlob []byte) error {
	if len(pub) != ed25519.PublicKeySize {
		return errors.New("agentauth: missing agent key")
	}
	att, err := parseTPM2BAttest(quoteBlob)
	if err != nil {
		return err
	}
	want := TPMQualifyingData(agentID, pub)
	if len(att.extraData) != len(want) || subtle.ConstantTimeCompare(att.extraData, want) != 1 {
		return errors.New("agentauth: quote qualifying data does not match agent identity")
	}
	return nil
}

func parseTPM2BAttest(quoteBlob []byte) (parsedTPMSAttest, error) {
	var out parsedTPMSAttest
	if len(quoteBlob) < 2 || len(quoteBlob) > maxTPMQuoteBytes {
		return out, errors.New("agentauth: malformed quote")
	}
	size := int(binary.BigEndian.Uint16(quoteBlob[:2]))
	attestBytes := quoteBlob[2:]
	if size != len(attestBytes) {
		return out, errors.New("agentauth: malformed quote")
	}
	att, err := parseTPMSAttest(attestBytes)
	if err != nil {
		return out, fmt.Errorf("agentauth: %w", err)
	}
	return att, nil
}

type tpmVerifier struct {
	ak           crypto.PublicKey
	expectedPCRs [][]byte
}

// tpmAttestation is the JSON envelope stored in agent.attestation_file for TPM
// mode. Both fields are standard base64 of the binary structures written by
// `tpm2_quote -m quote.bin -s signature.bin`.
type tpmAttestation struct {
	Quote     string `json:"quote"`
	Signature string `json:"signature"`
}

func (v *tpmVerifier) Verify(_ context.Context, agentID string, publicKey ed25519.PublicKey, token string) error {
	if len(publicKey) != ed25519.PublicKeySize {
		return &AttestationError{Reason: "missing agent key"}
	}
	if token == "" {
		return &AttestationError{Reason: "missing token"}
	}
	if len(token) > 16<<10 {
		return &AttestationError{Reason: "token too large"}
	}
	var env tpmAttestation
	if err := json.Unmarshal([]byte(token), &env); err != nil {
		return &AttestationError{Reason: "malformed attestation"}
	}
	quoteBlob, err := base64.StdEncoding.DecodeString(env.Quote)
	if err != nil || len(quoteBlob) < 2 || len(quoteBlob) > maxTPMQuoteBytes {
		return &AttestationError{Reason: "malformed quote"}
	}
	att, err := parseTPM2BAttest(quoteBlob)
	if err != nil {
		return &AttestationError{Reason: "malformed quote"}
	}
	attestBytes := quoteBlob[2:]
	want := TPMQualifyingData(agentID, publicKey)
	if len(att.extraData) != len(want) || subtle.ConstantTimeCompare(att.extraData, want) != 1 {
		return &AttestationError{Reason: "qualifying data mismatch"}
	}
	if len(att.pcrDigests) != len(v.expectedPCRs) {
		return &AttestationError{Reason: "pcr digest count mismatch"}
	}
	for i := range v.expectedPCRs {
		if len(att.pcrDigests[i]) != len(v.expectedPCRs[i]) ||
			subtle.ConstantTimeCompare(att.pcrDigests[i], v.expectedPCRs[i]) != 1 {
			return &AttestationError{Reason: "pcr digest mismatch"}
		}
	}
	sigBlob, err := base64.StdEncoding.DecodeString(env.Signature)
	if err != nil || len(sigBlob) == 0 || len(sigBlob) > maxTPMQuoteBytes {
		return &AttestationError{Reason: "malformed signature"}
	}
	if err := verifyTPMSignature(v.ak, attestBytes, sigBlob); err != nil {
		return &AttestationError{Reason: err.Error()}
	}
	return nil
}

type parsedTPMSAttest struct {
	extraData  []byte
	pcrDigests [][]byte
}

func parseTPMSAttest(raw []byte) (parsedTPMSAttest, error) {
	var out parsedTPMSAttest
	c := tpmCursor{b: raw}
	magic, err := c.u32()
	if err != nil || magic != tpmGeneratedMagic {
		return out, errors.New("bad attestation magic")
	}
	attestType, err := c.u16()
	if err != nil || attestType != tpmStAttestQuote {
		return out, errors.New("not a quote attestation")
	}
	if _, err := c.tpm2b(); err != nil { // qualifiedSigner
		return out, errors.New("malformed qualified signer")
	}
	extra, err := c.tpm2b()
	if err != nil {
		return out, errors.New("malformed extra data")
	}
	if _, err := c.skip(17); err != nil { // TPMS_CLOCK_INFO
		return out, errors.New("malformed clock info")
	}
	if _, err := c.u64(); err != nil { // firmwareVersion
		return out, errors.New("malformed firmware version")
	}
	// TPMS_QUOTE_INFO: TPML_PCR_SELECTION then TPML_DIGEST.
	selCount, err := c.u32()
	if err != nil || selCount == 0 || selCount > 16 {
		return out, errors.New("malformed pcr selection")
	}
	selectedAny := false
	for i := uint32(0); i < selCount; i++ {
		alg, err := c.u16()
		if err != nil || alg != tpmAlgSHA256 {
			return out, errors.New("unsupported pcr bank")
		}
		sizeOfSelect, err := c.u8()
		if err != nil || sizeOfSelect == 0 || sizeOfSelect > 8 {
			return out, errors.New("malformed pcr selection")
		}
		bitmap, err := c.skip(int(sizeOfSelect))
		if err != nil {
			return out, errors.New("malformed pcr selection")
		}
		for _, b := range bitmap {
			if b != 0 {
				selectedAny = true
			}
		}
	}
	if !selectedAny {
		return out, errors.New("empty pcr selection")
	}
	digestCount, err := c.u32()
	if err != nil || digestCount == 0 || digestCount > 16 {
		return out, errors.New("malformed pcr digests")
	}
	digests := make([][]byte, 0, digestCount)
	for i := uint32(0); i < digestCount; i++ {
		d, err := c.tpm2b()
		if err != nil || len(d) == 0 || len(d) > 64 {
			return out, errors.New("malformed pcr digest")
		}
		digests = append(digests, d)
	}
	if !c.done() {
		return out, errors.New("trailing bytes in attestation")
	}
	out.extraData = extra
	out.pcrDigests = digests
	return out, nil
}

func verifyTPMSignature(pub crypto.PublicKey, message, sig []byte) error {
	c := tpmCursor{b: sig}
	alg, err := c.u16()
	if err != nil {
		return errors.New("malformed signature")
	}
	hashAlg, err := c.u16()
	if err != nil {
		return errors.New("malformed signature")
	}
	if hashAlg != tpmAlgSHA256 {
		return errors.New("unsupported signature hash")
	}
	sum := sha256.Sum256(message)
	switch alg {
	case tpmAlgRSASSA:
		rawSig, err := c.tpm2b()
		if err != nil || !c.done() {
			return errors.New("malformed signature")
		}
		key, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("ak key type mismatch")
		}
		if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], rawSig); err != nil {
			return errors.New("bad signature")
		}
		return nil
	case tpmAlgECDSA:
		rRaw, err := c.tpm2b()
		if err != nil {
			return errors.New("malformed signature")
		}
		sRaw, err := c.tpm2b()
		if err != nil || !c.done() {
			return errors.New("malformed signature")
		}
		key, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			return errors.New("ak key type mismatch")
		}
		r := new(big.Int).SetBytes(rRaw)
		s := new(big.Int).SetBytes(sRaw)
		if r.Sign() == 0 || s.Sign() == 0 || !ecdsa.Verify(key, sum[:], r, s) {
			return errors.New("bad signature")
		}
		return nil
	default:
		return errors.New("unsupported signature algorithm")
	}
}

func loadTPMAKPublicKey(path string) (crypto.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agentauth: read TPM AK public key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		raw, derr := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(data)))
		if derr != nil {
			return nil, errors.New("agentauth: TPM AK public key must be PEM or base64 DER")
		}
		pub, perr := x509.ParsePKIXPublicKey(raw)
		if perr != nil {
			return nil, errors.New("agentauth: parse TPM AK public key")
		}
		return validateTPMAK(pub)
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errors.New("agentauth: parse TPM AK public key")
	}
	return validateTPMAK(pub)
}

func validateTPMAK(pub crypto.PublicKey) (crypto.PublicKey, error) {
	switch pub.(type) {
	case *rsa.PublicKey, *ecdsa.PublicKey:
		return pub, nil
	default:
		return nil, errors.New("agentauth: TPM AK public key must be RSA or ECDSA")
	}
}

type tpmCursor struct {
	b []byte
	i int
}

func (c *tpmCursor) u8() (byte, error) {
	if c.i+1 > len(c.b) {
		return 0, errors.New("short buffer")
	}
	v := c.b[c.i]
	c.i++
	return v, nil
}

func (c *tpmCursor) u16() (uint16, error) {
	if c.i+2 > len(c.b) {
		return 0, errors.New("short buffer")
	}
	v := binary.BigEndian.Uint16(c.b[c.i:])
	c.i += 2
	return v, nil
}

func (c *tpmCursor) u32() (uint32, error) {
	if c.i+4 > len(c.b) {
		return 0, errors.New("short buffer")
	}
	v := binary.BigEndian.Uint32(c.b[c.i:])
	c.i += 4
	return v, nil
}

func (c *tpmCursor) u64() (uint64, error) {
	if c.i+8 > len(c.b) {
		return 0, errors.New("short buffer")
	}
	v := binary.BigEndian.Uint64(c.b[c.i:])
	c.i += 8
	return v, nil
}

func (c *tpmCursor) tpm2b() ([]byte, error) {
	size, err := c.u16()
	if err != nil {
		return nil, err
	}
	return c.skip(int(size))
}

func (c *tpmCursor) skip(n int) ([]byte, error) {
	if n < 0 || c.i+n > len(c.b) {
		return nil, errors.New("short buffer")
	}
	v := c.b[c.i : c.i+n]
	c.i += n
	return v, nil
}

func (c *tpmCursor) done() bool { return c.i == len(c.b) }

package claude

import (
	"reflect"
	"testing"

	tls "github.com/refraction-networking/utls"
)

// TestFleetClaudeOAuthHelloOmitsMLDSA pins the fleet seam t_e7060630 (operator
// ruling 2026-12-21): the ClientHello of the Claude OAuth calls
// (/api/oauth/profile, /v1/oauth/token) offers exactly the signature_algorithms
// the fleet sent before the v8.1.35 merge, and never the ML-DSA schemes
// (0x0904-0x0906) upstream added for Claude Code 2.1.351. The fleet's pinned CLI
// 2.1.290 does not offer them. It reads the hello the transport puts on the wire.
//
// Ed25519 (0x0807) and ECDSA P-521 (0x0603) are in the list because the fleet
// sends them today; the pinned CLI does not. Removing them is a separate decision.
func TestFleetClaudeOAuthHelloOmitsMLDSA(t *testing.T) {
	t.Parallel()

	want := []uint16{0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601, 0x0807, 0x0603, 0x0201}

	spec, err := (&tls.Fingerprinter{}).FingerprintClientHello(captureClaudeOAuthClientHello(t))
	if err != nil {
		t.Fatal(err)
	}
	var got []uint16
	for _, ext := range spec.Extensions {
		if sa, ok := ext.(*tls.SignatureAlgorithmsExtension); ok {
			for _, alg := range sa.SupportedSignatureAlgorithms {
				got = append(got, uint16(alg))
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OAuth hello signature_algorithms = %04x, want %04x", got, want)
	}
}

package helps

import (
	"reflect"
	"testing"

	tls "github.com/refraction-networking/utls"
)

// TestFleetClaudeCodeHelloOmitsEd25519AndP521 pins the fleet seam t_12db1506
// (owner ruling Discord 1580521429315751967): the direct-Anthropic ClientHello
// offers exactly the pinned Claude Code CLI 2.1.290's signature_algorithms, in
// its order, and never Ed25519 (0x0807), ECDSA P-521 (0x0603) or the ML-DSA
// schemes upstream added for 2.1.351 (0x0904-0x0906). It reads both
// the spec and the hello the spec actually puts on the wire.
func TestFleetClaudeCodeHelloOmitsEd25519AndP521(t *testing.T) {
	t.Parallel()

	// Genuine CLI 2.1.290 capture (t_1913da66 round 4, fresh /v1/messages hello).
	want := []uint16{0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601, 0x0201}
	forbidden := map[uint16]string{0x0807: "Ed25519", 0x0603: "ECDSA P-521", 0x0904: "ML-DSA-44", 0x0905: "ML-DSA-65", 0x0906: "ML-DSA-87"}

	check := func(source string, got []uint16) {
		t.Helper()
		for _, alg := range got {
			if name, bad := forbidden[alg]; bad {
				t.Errorf("%s offers %s (0x%04x); the pinned CLI 2.1.290 does not", source, name, alg)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s signature_algorithms = %04x, want the CLI 2.1.290 list %04x", source, got, want)
		}
	}

	var fromSpec []uint16
	found := false
	for _, ext := range claudeCodeTLSClientHelloSpec().Extensions {
		if sa, ok := ext.(*tls.SignatureAlgorithmsExtension); ok {
			found = true
			for _, alg := range sa.SupportedSignatureAlgorithms {
				fromSpec = append(fromSpec, uint16(alg))
			}
		}
	}
	if !found {
		t.Fatal("claudeCodeTLSClientHelloSpec has no signature_algorithms extension")
	}
	check("spec", fromSpec)

	spec, err := (&tls.Fingerprinter{}).FingerprintClientHello(captureClaudeCodeClientHello(t))
	if err != nil {
		t.Fatal(err)
	}
	check("wire hello", summarizeClaudeCodeClientHelloSpec(t, spec).SignatureAlgorithms)
}

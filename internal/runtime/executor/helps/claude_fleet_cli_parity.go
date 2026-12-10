package helps

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

// Fleet seam (CLI wire parity, card t_1913da66): what a unit sends upstream
// must equal what the pinned Claude Code CLI sends to api.anthropic.com.
// Upstream 704d76b3 completes first-party requests the way Claude Code 2.1.321
// does, including the tool-provenance-2026-10-26 beta and the
// X-Claude-Code-Sandy-Plover header. The fleet's pinned CLI (2.1.290, measured
// first-party against a loopback recorder) sends neither, so for an outgoing
// claude-cli User-Agent older than 2.1.321 both are dropped unless the caller
// itself sent them.

const (
	fleetToolProvenanceBeta = "tool-provenance-2026-10-26"
	fleetSandyPloverHeader  = "X-Claude-Code-Sandy-Plover"
)

var fleetFirstPartyCompletionVersion = claudeCLIVersion{major: 2, minor: 1, patch: 321}

// ApplyClaudeFleetCLIWireParity removes the first-party completions the
// outgoing request's CLI version does not send. out is the upstream request
// header set after it is fully built; incoming is the caller's header set.
func ApplyClaudeFleetCLIWireParity(out, incoming http.Header) {
	if out == nil {
		return
	}
	version, ok := parseClaudeCLIVersion(out.Get("User-Agent"))
	if !ok || version.Compare(fleetFirstPartyCompletionVersion) >= 0 {
		return
	}
	if HeaderValueCaseInsensitive(incoming, fleetSandyPloverHeader) == "" {
		out.Del(fleetSandyPloverHeader)
	}
	if callerSentBeta(incoming, fleetToolProvenanceBeta) {
		return
	}
	betas := out.Values("Anthropic-Beta")
	if len(betas) == 0 {
		return
	}
	kept := make([]string, 0, 16)
	for _, value := range betas {
		for _, beta := range strings.Split(value, ",") {
			if beta = strings.TrimSpace(beta); beta != "" && beta != fleetToolProvenanceBeta {
				kept = append(kept, beta)
			}
		}
	}
	if len(kept) == 0 {
		out.Del("Anthropic-Beta")
		return
	}
	out.Set("Anthropic-Beta", strings.Join(kept, ","))
}

// fleetPromptIDSalt is drawn once per process from crypto/rand.
var fleetPromptIDSalt = func() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return uuid.NewString()
	}
	return hex.EncodeToString(b[:])
}()

// FleetClaudePromptIDSeed is the seed for a prompt id CPA has to synthesise.
// Upstream seeds with the prompt text alone ("cpa:prompt:" + text), so equal
// prompts carry one cc_prompt_id across sessions, subscriptions and units; the
// CLI draws a random id per prompt. Salting with a per-process secret plus the
// credential and session keeps a retry of the same prompt on the same id (as
// the CLI's retry does) while the id is unpredictable and never shared between
// sessions or subscriptions.
func FleetClaudePromptIDSeed(credentialIdentity, sessionID, promptText string) string {
	return "cpa:prompt:" + fleetPromptIDSalt + "\x00" + credentialIdentity + "\x00" + sessionID + "\x00" + promptText
}

// FleetClaudeCLITurnPosition returns cc_prompt_index and cc_turn_index the way
// the pinned CLI computes them, for a billing block stamped with ccVersion
// older than 2.1.321 (ok=false otherwise, or when messages holds no prompt).
// Measured first-party on 2.1.290 (three prompts in one session, tui and sdk;
// the CLI's turn-position code, Ifn/tit): every prompt the user sends is a new
// turn (turn index 1, 2, 3, ...); the prompt index counts only human-origin
// turns, starting at 1, and stays 0 for sdk-origin turns; a tool_result
// continuation keeps the position of the prompt it continues. Upstream counts
// a new prompt as prompt+1 / turn 1 and a continuation as turn+1, and resets
// to 0/1 without a native session id, which the CLI behind a proxy base URL
// does not send. The transcript carries every prompt, so the position is
// derived from it: the same value on a retry, after a unit restart, and on
// whichever unit serves the request.
func FleetClaudeCLITurnPosition(ccVersion, turnOrigin string, messages ojson.Result) (promptIndex, turnIndex int, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(ccVersion), ".", 4)
	if len(parts) < 3 {
		return 0, 0, false
	}
	version, okVersion := parseClaudeSemver(strings.Join(parts[:3], "."))
	if !okVersion || version.Compare(fleetFirstPartyCompletionVersion) >= 0 || !messages.IsArray() {
		return 0, 0, false
	}
	for _, msg := range messages.Array() {
		if msg.Get("role").String() != "user" {
			continue
		}
		prompt := true
		if content := msg.Get("content"); content.IsArray() {
			for _, part := range content.Array() {
				if part.Get("type").String() == "tool_result" {
					prompt = false
					break
				}
			}
		}
		if prompt {
			turnIndex++
		}
	}
	if turnIndex == 0 {
		return 0, 0, false
	}
	if turnOrigin == "human" {
		promptIndex = turnIndex
	}
	return promptIndex, turnIndex, true
}

func callerSentBeta(incoming http.Header, want string) bool {
	for _, value := range HeaderValuesCaseInsensitive(incoming, "Anthropic-Beta") {
		for _, beta := range strings.Split(value, ",") {
			if strings.TrimSpace(beta) == want {
				return true
			}
		}
	}
	return false
}

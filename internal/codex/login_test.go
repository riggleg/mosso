package codex

import (
	"strings"
	"testing"
	"time"
)

// deviceOutput is what `codex login --device-auth` 0.177.3 prints to stdout
// when it is not a terminal (the code is made up).
const deviceOutput = "\nWelcome to Codex [v\x1b[90m0.177.3\x1b[0m]\n\x1b[90mOpenAI's command-line coding agent\x1b[0m\n\n" +
	"Follow these steps to sign in with ChatGPT using device code authorization:\n\n" +
	"1. Open this link in your browser and sign in to your account\n   \x1b[94mhttps://auth.openai.com/codex/device\x1b[0m\n\n" +
	"2. Enter this one-time code \x1b[90m(expires in 15 minutes)\x1b[0m\n   \x1b[94mABCD-EFGH1\x1b[0m\n\n" +
	"\x1b[90mContinue only if you started this login in Codex. If a website or another person gave you this code, cancel.\x1b[0m\n\n"

func TestParseDeviceCode(t *testing.T) {
	dc, ok := ParseDeviceCode(deviceOutput)
	if !ok || dc.URL != "https://auth.openai.com/codex/device" || dc.Code != "ABCD-EFGH1" || dc.Expires != 15*time.Minute {
		t.Fatalf("ParseDeviceCode = %+v, %v", dc, ok)
	}
	// Output arrives in pieces: nothing until the code's line is complete.
	cut := strings.Index(deviceOutput, "EFGH1")
	for _, partial := range []string{"", deviceOutput[:100], deviceOutput[:cut], deviceOutput[:cut+5]} {
		if dc, ok := ParseDeviceCode(partial); ok {
			t.Fatalf("ParseDeviceCode(%q) = %+v before the code was printed", partial, dc)
		}
	}
	if dc, ok := ParseDeviceCode(deviceOutput[:cut+10]); !ok || dc.Code != "ABCD-EFGH1" {
		t.Fatalf("ParseDeviceCode with the code's line = %+v, %v", dc, ok)
	}
	// Something that is not a code is not taken for one.
	if _, ok := ParseDeviceCode("https://x.example\nEnter this one-time code\n   Error: boom\n"); ok {
		t.Fatal("an error line was taken for the code")
	}
	if got := StripANSI("\x1b[94mhi\x1b[0m"); got != "hi" {
		t.Fatalf("StripANSI = %q", got)
	}
}

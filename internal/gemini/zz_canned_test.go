package gemini

import "testing"

func TestGeminiErrorReplyRecognisesGenericEnglishCannedFailure(t *testing.T) {
	cases := []string{
		"Something went wrong. Please try again later.",
		"something went wrong. please try again later.",
		"Something went wrong, please try again later.",
		"Something went wrong. Please try again.",
		"An error occurred. Please try again.",
		"I'm sorry, something went wrong.",
	}
	for _, c := range cases {
		if got := GeminiErrorReply(c); got == "" {
			t.Fatalf("not recognised as a canned error reply: %q", c)
		}
	}
}

func TestGeminiErrorReplyLeavesRealAnswerAlone(t *testing.T) {
	cases := []string{
		"The retry helper swallows the last error, so callers cannot tell why it failed.",
		"VERDICT: FAIL — the handler logs 'something went wrong' instead of returning the error.",
	}
	for _, c := range cases {
		if got := GeminiErrorReply(c); got != "" {
			t.Fatalf("false positive on a real answer %q -> %q", c, got)
		}
	}
}

package invocation

import "testing"

func TestMentionRequests(t *testing.T) {
	for _, tc := range []struct {
		body, text, command, explicit string
		found                         bool
	}{
		{"@pairwithmeai explain this failure", "explain this failure", "/ask", "", true},
		{"Please @PAIRWITHMEAI compare `a.go` and `b.go`\nKeep the examples.", "Please  compare `a.go` and `b.go`\nKeep the examples.", "/ask", "", true},
		{"@pairwithmeai: why?", ": why?", "/ask", "", true},
		{"@pairwithmeai /review this", "/review this", "/review", "/review", true},
		{"@pairwithmeai /implement this", "/implement this", "/implement", "/implement", true},
		{"@pairwithmeai /implementing this", "/implementing this", "/ask", "", true},
		{"@pairwithmeai /spec this", "/spec this", "/spec", "/spec", true},
		{"@pairwithmeai /plan this", "/plan this", "", "", true},
		{"@PAIRWITHMEAI /PLAN", "/PLAN", "", "", true},
		{"@pairwithmeai /cancel", "/cancel", "/cancel", "/cancel", true},
		{"@pairwithmeai /status", "/status", "/status", "/status", true},
		{"@PAIRWITHMEAI /StAtUs", "/StAtUs", "/status", "/status", true},
		{"@pairwithmeai\t\r\n /STATUS: please", "/STATUS: please", "/status", "/status", true},
		{"Please @pairwithmeai /status now", "Please  /status now", "/status", "/status", true},
		{"@pairwithmeai /statuses", "/statuses", "/ask", "", true},
		{"@pairwithmeai /status-more", "/status-more", "/ask", "", true},
		{"@pairwithmeai /status/other", "/status/other", "/ask", "", true},
		{"@pairwithmeai /status_extra", "/status_extra", "/ask", "", true},
		{"@pairwithmeai /statusé", "/statusé", "/ask", "", true},
		{"@pairwithmeai /status2", "/status2", "/ask", "", true},
		{"@pairwithmeai please /status", "please /status", "/ask", "", true},
		{"/status", "/status", "", "", false},
		{"  /status  ", "  /status  ", "", "", false},
		{"@pairwithmeai/status", "@pairwithmeai/status", "", "", false},
		{"@pairwithmeai-bot /status", "@pairwithmeai-bot /status", "", "", false},
		{"name@pairwithmeai /status", "name@pairwithmeai /status", "", "", false},
		{"@pairwithme /status", "@pairwithme /status", "", "", false},
		{"<!-- pairwithme-result:x -->\n@pairwithmeai /status", "<!-- pairwithme-result:x -->\n@pairwithmeai /status", "", "", false},
		{"@pairwithmeai /review first @pairwithmeai /status", "/review first  /status", "/review", "/review", true},
		{"@pairwithmeai /status first @pairwithmeai /implement second", "/status first  /implement second", "/status", "/status", true},
		{"@pairwithmeai help @pairwithmeai please", "help  please", "/ask", "", true},
		{"@pairwithmeai \n", "", "", "", true},
		{"@pairwithmeai", "", "", "", true},
		{"plain comment", "plain comment", "", "", false},
		{"@pairwithmeai-bot help", "@pairwithmeai-bot help", "", "", false},
		{"@pairwithmeai_extra help", "@pairwithmeai_extra help", "", "", false},
		{"@pairwithmeaié help", "@pairwithmeaié help", "", "", false},
		{"@pairwithmeai2 help", "@pairwithmeai2 help", "", "", false},
		{"@pairwithmeai@ help", "@pairwithmeai@ help", "", "", false},
		{"@pairwithmeai/review", "@pairwithmeai/review", "", "", false},
		{"name@pairwithmeai help", "name@pairwithmeai help", "", "", false},
		{"é@pairwithmeai help", "é@pairwithmeai help", "", "", false},
		{"2@pairwithmeai help", "2@pairwithmeai help", "", "", false},
		{"_@pairwithmeai help", "_@pairwithmeai help", "", "", false},
		{"@@pairwithmeai help", "@@pairwithmeai help", "", "", false},
		{"<!-- pairwithme-result:abc -->\n@pairwithmeai explain", "<!-- pairwithme-result:abc -->\n@pairwithmeai explain", "", "", false},
		{"<!-- pairwithme-result:abc kind=spec -->\n@pairwithmeai /implement", "<!-- pairwithme-result:abc kind=spec -->\n@pairwithmeai /implement", "", "", false},
		{"@pairwithme", "@pairwithme", "", "", false},
		{"@PAIRWITHME /review this", "@PAIRWITHME /review this", "", "", false},
		{"@pairwithme /implement this", "@pairwithme /implement this", "", "", false},
		{"@pairwithme /spec this", "@pairwithme /spec this", "", "", false},
		{"  @pairwithme explain  ", "  @pairwithme explain  ", "", "", false},
		{"@pairwithme /review this @pairwithmeai explain", "@pairwithme /review this  explain", "/ask", "", true},
		{"@pairwithme /implement this @pairwithmeai /review that", "@pairwithme /implement this  /review that", "/review", "/review", true},
		{"@pairwithmeai /REVIEW first @pairwithmeai /implement second", "/REVIEW first  /implement second", "/review", "/review", true},
		{"@pairwithmeai discuss this @pairwithmeai /implement it", "discuss this  /implement it", "/implement", "/implement", true},
		{"@pairwithmeai please review and implement this", "please review and implement this", "/ask", "", true},
		{"@pairwithmeai /review-more", "/review-more", "/ask", "", true},
		{"@pairwithmeai /review/other", "/review/other", "/ask", "", true},
		{"@pairwithmeai /review_extra", "/review_extra", "/ask", "", true},
		{"@pairwithmeai /reviewé", "/reviewé", "/ask", "", true},
		{"@pairwithmeai /review2", "/review2", "/ask", "", true},
		{"@pairwithmeai\t\r\n /ReViEw: this", "/ReViEw: this", "/review", "/review", true},
		{"  \t@pairwithmeai  keep\t these\nlines  \n", "keep\t these\nlines", "/ask", "", true},
		{"(@pairwithmeai), thanks!", "(), thanks!", "/ask", "", true},
		{"> @pairwithmeai explain", ">  explain", "/ask", "", true},
		{"`@pairwithmeai` explain", "`` explain", "/ask", "", true},
		{"```\n@pairwithmeai /review this\n```", "```\n /review this\n```", "/review", "/review", true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			text, found := RequestText(tc.body)
			if text != tc.text || found != tc.found {
				t.Errorf("RequestText() = (%q, %t), want (%q, %t)", text, found, tc.text, tc.found)
			}
			if got := Command(tc.body); got != tc.command {
				t.Errorf("Command() = %q, want %q", got, tc.command)
			}
			if got := ExplicitCommand(tc.body); got != tc.explicit {
				t.Errorf("ExplicitCommand() = %q, want %q", got, tc.explicit)
			}
		})
	}
}

func TestCancelCommand(t *testing.T) {
	for _, body := range []string{"/cancel", "@pairwithmeai /cancel", "@pairwithmeai /CANCEL"} {
		if Command(body) != "/cancel" {
			t.Fatal(body)
		}
	}
	for _, body := range []string{"please /cancel", "@pairwithmeai-bot /cancel", "<!-- pairwithme-result:x -->\n@pairwithmeai /cancel"} {
		if Command(body) == "/cancel" {
			t.Fatal(body)
		}
	}
}

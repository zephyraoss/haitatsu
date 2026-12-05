package imapserver

import "strings"

func baseSubject(subject string) (string, bool) {
	text := strings.Join(strings.Fields(subject), " ")
	replyOrForward := false
	for {
		var removed bool
		text, removed = trimSubjectTrailers(text)
		replyOrForward = replyOrForward || removed
		for {
			before := text
			text, removed = trimSubjectLeaders(text)
			replyOrForward = replyOrForward || removed
			text = trimLeadingBlob(text)
			if text == before {
				break
			}
		}
		inner, ok := unwrapForwardHeader(text)
		if !ok {
			return text, replyOrForward
		}
		text = inner
		replyOrForward = true
	}
}

func trimSubjectTrailers(text string) (string, bool) {
	removed := false
	for {
		trimmed := strings.TrimRight(text, " ")
		if hasSuffixFold(trimmed, "(fwd)") {
			trimmed = trimmed[:len(trimmed)-len("(fwd)")]
			removed = true
		}
		if trimmed == text {
			return text, removed
		}
		text = trimmed
	}
}

func trimSubjectLeaders(text string) (string, bool) {
	removed := false
	for {
		text = strings.TrimLeft(text, " ")
		rest, ok := cutReplyLeader(text)
		if !ok {
			return text, removed
		}
		text = rest
		removed = true
	}
}

func cutReplyLeader(text string) (string, bool) {
	for {
		rest, ok := cutBlob(text)
		if !ok {
			break
		}
		text = rest
	}
	switch {
	case hasPrefixFold(text, "re"):
		text = text[2:]
	case hasPrefixFold(text, "fwd"):
		text = text[3:]
	case hasPrefixFold(text, "fw"):
		text = text[2:]
	default:
		return "", false
	}
	text = strings.TrimLeft(text, " ")
	if rest, ok := cutBlob(text); ok {
		text = rest
	}
	rest, ok := strings.CutPrefix(text, ":")
	return rest, ok
}

func trimLeadingBlob(text string) string {
	rest, ok := cutBlob(text)
	if !ok || rest == "" {
		return text
	}
	return rest
}

func cutBlob(text string) (string, bool) {
	if !strings.HasPrefix(text, "[") {
		return "", false
	}
	end := strings.IndexAny(text[1:], "[]")
	if end < 0 || text[1+end] != ']' {
		return "", false
	}
	return strings.TrimLeft(text[end+2:], " "), true
}

func unwrapForwardHeader(text string) (string, bool) {
	if !hasPrefixFold(text, "[fwd:") || !strings.HasSuffix(text, "]") || len(text) < len("[fwd:]") {
		return "", false
	}
	return text[len("[fwd:") : len(text)-1], true
}

func hasPrefixFold(text, prefix string) bool {
	return len(text) >= len(prefix) && strings.EqualFold(text[:len(prefix)], prefix)
}

func hasSuffixFold(text, suffix string) bool {
	return len(text) >= len(suffix) && strings.EqualFold(text[len(text)-len(suffix):], suffix)
}

func asciiUpper(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		return r
	}, text)
}

package domain

import (
	"strings"
	"unicode"
)

// Language is a language autopilot answers the owner in, as its ISO 639-1 code.
type Language string

const (
	LanguageEnglish Language = "en"
	LanguageRussian Language = "ru"
)

// DetectLanguage returns Russian for a text with Cyrillic letters and at least as many Cyrillic as Latin letters,
// links and mentions not counted, and English for any other text.
func DetectLanguage(text string) Language {
	cyrillic, latin := 0, 0
	for _, word := range strings.Fields(text) {
		if strings.Contains(word, "://") || strings.HasPrefix(word, "<@") || strings.HasPrefix(word, "<!") ||
			strings.HasPrefix(word, "<#") {
			continue
		}
		for _, r := range word {
			switch {
			case unicode.Is(unicode.Cyrillic, r):
				cyrillic++
			case unicode.Is(unicode.Latin, r):
				latin++
			}
		}
	}
	if cyrillic > 0 && cyrillic >= latin {
		return LanguageRussian
	}
	return LanguageEnglish
}

// Name is the English name of the language, as a hand-over line names it.
func (l Language) Name() string {
	switch l {
	case LanguageEnglish:
		return "English"
	case LanguageRussian:
		return "Russian"
	}
	return string(l)
}

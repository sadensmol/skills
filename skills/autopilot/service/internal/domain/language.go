package domain

// Language is a language autopilot answers the owner in, as its ISO 639-1 code.
type Language string

const (
	LanguageEnglish Language = "en"
	LanguageRussian Language = "ru"
)

// DetectLanguage returns Russian for a text with Cyrillic letters and at least as many Cyrillic as Latin letters,
// links and mentions not counted, and English for any other text.
func DetectLanguage(text string) Language {
	return ""
}

// Name is the English name of the language, as a hand-over line names it.
func (l Language) Name() string {
	return ""
}

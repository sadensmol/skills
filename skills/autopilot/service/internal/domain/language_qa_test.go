package domain_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sadensmol/autopilot/internal/domain"
)

func TestDetectLanguage_RussianText_IsRussian(t *testing.T) {
	for _, text := range []string{
		"Почему в трибьюте только 39 фото?",
		"ПОКАЖИ СТАТУС",
		"да",
		"Сделай так,\nчтобы кнопка работала.",
	} {
		assert.Equal(t, domain.LanguageRussian, domain.DetectLanguage(text), text)
	}
}

func TestDetectLanguage_LinksAndMentionsAreNotCounted(t *testing.T) {
	for _, text := range []string{
		"Посмотри https://linear.example/acme/issue/ACM-7/add-a-health-endpoint-to-the-api",
		"Глянь <https://example.com/a/very/long/english/path/to/the/page|page>",
		"Да <@UABCDEFGHIJK>",
		"<!channel> Готово?",
		"Открой http://localhost:8080/admin/settings/notifications пожалуйста",
	} {
		assert.Equal(t, domain.LanguageRussian, domain.DetectLanguage(text), text)
	}
}

func TestDetectLanguage_RussianWithALatinIssueKey_IsRussian(t *testing.T) {
	assert.Equal(t, domain.LanguageRussian, domain.DetectLanguage("Почини ACM-7"))
}

func TestDetectLanguage_EqualCyrillicAndLatinCounts_IsRussian(t *testing.T) {
	assert.Equal(t, domain.LanguageRussian, domain.DetectLanguage("abc где"))
}

func TestDetectLanguage_MoreLatinThanCyrillic_IsEnglish(t *testing.T) {
	for _, text := range []string{
		"abcd где",
		"Please check why the word привет breaks the log",
		"café где",
	} {
		assert.Equal(t, domain.LanguageEnglish, domain.DetectLanguage(text), text)
	}
}

func TestDetectLanguage_TextWithoutCountedLetters_IsEnglish(t *testing.T) {
	for _, text := range []string{
		"",
		"   \n\t",
		"12345 !?",
		"🙂👍",
		"https://ru.wikipedia.org/wiki/Москва",
		"<@UABCDEFGHIJK>",
		"αβγδ",
		"日本語",
	} {
		assert.Equal(t, domain.LanguageEnglish, domain.DetectLanguage(text), "%q", text)
	}
}

func TestDetectLanguage_VeryLongText_IsDetected(t *testing.T) {
	assert.Equal(t, domain.LanguageRussian, domain.DetectLanguage(strings.Repeat("привет мир ", 100_000)))
	assert.Equal(t, domain.LanguageEnglish, domain.DetectLanguage(strings.Repeat("hello world ", 100_000)))
}

func TestDetectLanguage_EnglishText_IsEnglish(t *testing.T) {
	for _, text := range []string{
		"Add a health endpoint to the API",
		"status",
		"Why does the tribute show only 39 photos? See https://example.com/tribute",
	} {
		assert.Equal(t, domain.LanguageEnglish, domain.DetectLanguage(text), text)
	}
}

func TestLanguage_Name_IsTheEnglishNameOfTheLanguage(t *testing.T) {
	assert.Equal(t, "Russian", domain.LanguageRussian.Name())
	assert.Equal(t, "English", domain.LanguageEnglish.Name())
}

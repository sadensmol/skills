package usecase

import (
	"fmt"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
)

// languageNote is the language note of a hand-over line: it asks for the answer in the language of a message that
// is not English, and is empty for an English one, so those lines stay as they were.
func languageNote(m controllerslack.Message) string {
	lang := domain.DetectLanguage(m.Text)
	if lang == domain.LanguageEnglish {
		return ""
	}
	return fmt.Sprintf("The owner writes in %[1]s: answer in %[1]s. ", lang.Name())
}

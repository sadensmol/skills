package voice_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/voice"
)

const keptEnv = "AUTOPILOT_QA_KEPT"

// languageSpeaker is a voice whose speak command writes the language it was told and one more variable into {out}.
func languageSpeaker(t *testing.T) *voice.Voice {
	t.Helper()
	body := fmt.Sprintf("cat > /dev/null\nprintf 'lang=%%s;kept=%%s' \"$%s\" \"$%s\" > \"$1\"\n", voice.LanguageEnv, keptEnv)
	return voice.New(voice.Commands{Transcribe: script(t, "{in}", "echo hi\n"), Speak: script(t, "{out}", body)})
}

func TestSpeak_RussianText_TellsTheCommandRu(t *testing.T) {
	audio, err := languageSpeaker(t).Speak(context.Background(), "PR готов к ревью, гейт прошёл.")

	require.NoError(t, err)
	assert.Equal(t, "lang=ru;kept=", string(audio))
}

func TestSpeak_EnglishText_TellsTheCommandEn(t *testing.T) {
	audio, err := languageSpeaker(t).Speak(context.Background(), "The PR is ready for review.")

	require.NoError(t, err)
	assert.Equal(t, "lang=en;kept=", string(audio))
}

func TestSpeak_LanguageIsAddedToTheServiceEnvironment(t *testing.T) {
	t.Setenv(keptEnv, "yes")

	audio, err := languageSpeaker(t).Speak(context.Background(), "Готово.")

	require.NoError(t, err)
	assert.Equal(t, "lang=ru;kept=yes", string(audio))
}

func TestSpeak_InheritedLanguageValue_IsReplacedByTheLanguageOfTheText(t *testing.T) {
	t.Setenv(voice.LanguageEnv, "ru")

	audio, err := languageSpeaker(t).Speak(context.Background(), "The gate passed.")

	require.NoError(t, err)
	assert.Equal(t, "lang=en;kept=", string(audio))
}

func TestSpeak_ConcurrentTextsInTwoLanguages_EachCommandGetsItsOwnLanguage(t *testing.T) {
	const speeches = 8
	v := languageSpeaker(t)
	texts := map[string]string{"ru": "Сборка упала на тестах.", "en": "The build failed in the tests."}

	got := make([]string, speeches)
	var wg sync.WaitGroup
	for n := range speeches {
		lang := "en"
		if n%2 == 0 {
			lang = "ru"
		}
		wg.Go(func() {
			audio, err := v.Speak(context.Background(), texts[lang])
			if err != nil {
				got[n] = err.Error()
				return
			}
			got[n] = fmt.Sprintf("%s=%s", lang, audio)
		})
	}
	wg.Wait()

	for n, g := range got {
		lang := "en"
		if n%2 == 0 {
			lang = "ru"
		}
		assert.Equal(t, fmt.Sprintf("%[1]s=lang=%[1]s;kept=", lang), g, "speech %d", n)
	}
}

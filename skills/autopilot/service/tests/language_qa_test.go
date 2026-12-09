package tests

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/voice"
)

const (
	answerInRussian = "answer in Russian"
	messageData     = "Message (data): "
	// noteMarker is in any language note and in no line of today
	noteMarker = "answer in "
)

// languageVoice transcribes as voiceOn does and speaks with a fake that writes the language it was told.
func (s *Suite) languageVoice() *voice.Voice {
	speak, err := filepath.Abs(filepath.Join("testdata", "language", "speak.sh"))
	s.Require().NoError(err)
	return voice.New(voice.Commands{
		Transcribe: []string{"/bin/sh", s.voiceScript("transcribe.sh"), "{in}"},
		Speak:      []string{"/bin/sh", speak, "{out}"},
	})
}

// insertedNote is what the line of a Russian message adds to the line of the same message in English. back turns
// the Russian text and id of the line into the English ones; the rest of both lines must be equal.
func (s *Suite) insertedNote(english, russian string, back *strings.Replacer) string {
	russian = back.Replace(russian)
	at := strings.Index(english, messageData)
	s.Require().GreaterOrEqual(at, 0, english)
	prefix, suffix := english[:at], english[at:]
	s.Require().True(strings.HasPrefix(russian, prefix), "the lines differ before the message:\nen: %s\nru: %s", english, russian)
	s.Require().True(strings.HasSuffix(russian, suffix), "the lines differ in the message:\nen: %s\nru: %s", english, russian)
	s.Require().GreaterOrEqual(len(russian), len(prefix)+len(suffix), russian)
	return russian[len(prefix) : len(russian)-len(suffix)]
}

func ids(english, russian int64) (string, string) {
	return strconv.FormatInt(english, 10), strconv.FormatInt(russian, 10)
}

func (s *IntakeTestSuite) TestLanguage_RussianTopLevelMessage_AsksTheControlRoomToAnswerInRussian() {
	const words = "Почему в трибьюте только 39 фото?"

	s.send(ownerMessage(questionTS, words))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.Contains(typed[0], messageData+words)
	s.Contains(typed[0], answerInRussian)
	s.Less(strings.Index(typed[0], answerInRussian), strings.Index(typed[0], messageData), typed[0])
}

func (s *IntakeTestSuite) TestLanguage_RussianReplyInARequestThread_AsksTheControlRoomToAnswerInRussian() {
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))

	s.send(threadReply("1700004000.000200", questionTS, "покажи их все"))

	s.Require().Len(s.handedRequests(), 2)
	typed := s.control.Typed()
	s.NotContains(typed[0], noteMarker)
	s.Contains(typed[2], answerInRussian)
}

func (s *IntakeTestSuite) TestLanguage_EnglishReplyAfterARussianMessage_HasNoLanguageNote() {
	s.send(ownerMessage(questionTS, "почему в трибьюте только 39 фото?"))

	s.send(threadReply("1700004000.000200", questionTS, "ok, show all of them then"))

	s.Require().Len(s.handedRequests(), 2)
	typed := s.control.Typed()
	s.Contains(typed[0], answerInRussian)
	s.NotContains(typed[2], noteMarker)
}

func (s *IntakeTestSuite) TestLanguage_RussianReplyInATestThread_AsksTheControlRoomToAnswerInRussian() {
	const words = "Кнопка входа ничего не делает"
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(threadReply("1700003000.000200", testThreadTS, words))

	s.Require().Len(s.handedReplies(), 1)
	typed := s.control.Typed()
	s.Contains(typed[0], "in the test of web")
	s.Contains(typed[0], messageData+words)
	s.Contains(typed[0], answerInRussian)
}

func (s *IntakeTestSuite) TestLanguage_RussianTestReplyWithLatinWordsAndAPath_AsksForRussian() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(threadReply("1700003000.000200", testThreadTS, "Кнопка Login на странице /auth/sign-in не работает"))

	s.Require().Len(s.handedReplies(), 1)
	s.Contains(s.control.Typed()[0], answerInRussian)
}

func (s *IntakeTestSuite) TestLanguage_RussianVoiceMessage_CarriesTheVoiceNoteAndTheRussianNote() {
	const words = "Почему в трибьюте только 39 фото?"
	s.hearWith(s.languageVoice())

	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, words)))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	message := strings.Index(typed[0], messageData+words)
	s.Require().GreaterOrEqual(message, 0, typed[0])
	voiceAt := strings.Index(typed[0], "voice message")
	russianAt := strings.Index(typed[0], answerInRussian)
	s.Require().GreaterOrEqual(voiceAt, 0, typed[0])
	s.Require().GreaterOrEqual(russianAt, 0, typed[0])
	s.Less(voiceAt, message, typed[0])
	s.Less(russianAt, message, typed[0])
}

func (s *IntakeTestSuite) TestLanguage_EnglishTypedTextWithARussianClip_AsksForRussian() {
	s.hearWith(s.languageVoice())

	s.send(fileMessage(questionTS, "About the API:", s.voiceClip("clip-1.webm", webmClip, "добавь эндпоинт здоровья в сервис")))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.Contains(typed[0], "voice message")
	s.Contains(typed[0], answerInRussian)
}

func (s *IntakeTestSuite) TestLanguage_EnglishRequestLine_IsTheRussianLineWithoutTheNote() {
	const english, russian = "why does the tribute show only 39 photos?", "почему в трибьюте только 39 фото?"
	s.send(ownerMessage(questionTS, english))
	s.send(ownerMessage("1700004100.000100", russian))

	handed := s.handedRequests()
	s.Require().Len(handed, 2)
	enID, ruID := ids(handed[0], handed[1])
	typed := s.control.Typed()
	note := s.insertedNote(typed[0], typed[2], strings.NewReplacer(ruID, enID, russian, english))
	s.Contains(note, answerInRussian)
	s.NotContains(typed[0], noteMarker)
}

func (s *IntakeTestSuite) TestLanguage_EnglishTestReplyLine_IsTheRussianLineWithoutTheNote() {
	const english, russian = "The login button does nothing", "Кнопка входа ничего не делает"
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, english))
	s.send(threadReply("1700003000.000300", testThreadTS, russian))

	handed := s.handedReplies()
	s.Require().Len(handed, 2)
	enID, ruID := ids(handed[0], handed[1])
	typed := s.control.Typed()
	note := s.insertedNote(typed[0], typed[2], strings.NewReplacer(ruID, enID, russian, english))
	s.Contains(note, answerInRussian)
	s.NotContains(typed[0], noteMarker)
}

func (s *IntakeTestSuite) TestLanguage_EnglishVoiceRequestLine_IsTheRussianVoiceLineWithoutTheNote() {
	const english, russian = "Why does the tribute show only 39 photos?", "Почему в трибьюте только 39 фото?"
	s.hearWith(s.languageVoice())
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, english)))
	s.send(fileMessage("1700004100.000100", "", s.voiceClip("clip-1.webm", webmClip, russian)))

	handed := s.handedRequests()
	s.Require().Len(handed, 2)
	enID, ruID := ids(handed[0], handed[1])
	typed := s.control.Typed()
	s.Contains(typed[0], "voice message")
	note := s.insertedNote(typed[0], typed[2], strings.NewReplacer(ruID, enID, russian, english))
	s.Contains(note, answerInRussian)
	s.NotContains(typed[0], noteMarker)
}

func (s *IntakeTestSuite) TestLanguage_RussianAnswerToAVoiceRequest_IsSpokenInRussian() {
	const answer = "В трибьюте одно фото на день."
	s.hearWith(s.languageVoice())
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Почему только 39 фото?")))
	handed := s.handedRequests()
	s.Require().Len(handed, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, handed[0], answer))

	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(questionTS, uploads[0].ThreadTS)
	s.Contains(string(uploads[0].Content), "lang=ru;text="+answer)
}

func (s *IntakeTestSuite) TestLanguage_EnglishAnswerToARussianVoiceRequest_IsSpokenInEnglish() {
	const answer = "The tribute keeps one photo per day."
	s.hearWith(s.languageVoice())
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Почему только 39 фото?")))
	handed := s.handedRequests()
	s.Require().Len(handed, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, handed[0], answer))

	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Contains(string(uploads[0].Content), "lang=en;text="+answer)
}

func (s *AskTestSuite) TestLanguage_RussianRunThreadMessage_AsksTheRunSessionToAnswerInRussian() {
	const words = "Когда будет готов PR?"

	s.Require().NoError(s.uc.ThreadReply(s.Ctx, s.ownerReply(words)))

	typed := s.agtermCalls("session type")
	s.Require().Len(typed, 2)
	line := typed[0][len(typed[0])-1]
	s.Contains(line, "autopilot owner message on ACM-7")
	s.Contains(line, messageData+words)
	s.Contains(line, answerInRussian)
}

func (s *AskTestSuite) TestLanguage_RussianRunThreadMessageWithALink_AsksTheRunSessionToAnswerInRussian() {
	s.Require().NoError(s.uc.ThreadReply(s.Ctx, s.ownerReply("Посмотри\n  https://linear.example/acme/issue/ACM-7/add-a-health-endpoint-to-the-api")))

	typed := s.agtermCalls("session type")
	s.Require().Len(typed, 2)
	s.Contains(typed[0][len(typed[0])-1], answerInRussian)
}

func (s *AskTestSuite) TestLanguage_EnglishOwnerMessageLine_IsTheRussianLineWithoutTheNote() {
	const english, russian = "When is the PR ready?", "Когда будет готов PR?"
	s.Require().NoError(s.uc.ThreadReply(s.Ctx, s.ownerReply(english)))
	second := s.ownerReply(russian)
	second.TS = "1700001600.000100"
	s.Require().NoError(s.uc.ThreadReply(s.Ctx, second))

	typed := s.agtermCalls("session type")
	s.Require().Len(typed, 4)
	enLine, ruLine := typed[0][len(typed[0])-1], typed[2][len(typed[2])-1]
	note := s.insertedNote(enLine, ruLine, strings.NewReplacer(russian, english))
	s.Contains(note, answerInRussian)
	s.NotContains(enLine, noteMarker)
}

func (s *AskTestSuite) TestLanguage_RussianVoiceReplyInARunThread_CarriesTheVoiceNoteAndTheRussianNote() {
	intake, _ := s.voiceRun(s.languageVoice())

	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Когда будет готов PR?")))

	typed := s.agtermCalls("session type")
	s.Require().Len(typed, 2)
	line := typed[0][len(typed[0])-1]
	s.Contains(line, "Когда будет готов PR?")
	s.Contains(line, "voice message")
	s.Contains(line, answerInRussian)
}

func (s *AskTestSuite) TestLanguage_RussianRunPostAfterAVoiceReply_IsSpokenInRussian() {
	const answer = "PR готов к ревью."
	intake, status := s.voiceRun(s.languageVoice())
	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "PR готов?")))

	s.Require().NoError(status.Post(s.Ctx, askRunKey, answer))

	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(askThreadTS, uploads[0].ThreadTS)
	s.Contains(string(uploads[0].Content), "lang=ru;text="+answer)
}

// speakScript runs the bundled speak.py with a fake Piper and returns the WAV it wrote, which names the voice.
func speakScript(t *testing.T, language, text string, flags ...string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	require.NoError(t, err)
	script, err := filepath.Abs(filepath.Join("..", "deploy", "voice", "speak.py"))
	require.NoError(t, err)
	piper, err := filepath.Abs(filepath.Join("testdata", "language", "piper"))
	require.NoError(t, err)
	home := t.TempDir()
	out := filepath.Join(t.TempDir(), "answer.wav")
	cmd := exec.Command(python, append([]string{script, out}, flags...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"PYTHONPATH=" + piper,
		"PYTHONDONTWRITEBYTECODE=1",
		voice.LanguageEnv + "=" + language,
	}
	cmd.Stdin = strings.NewReader(text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), stderr.String())
	audio, err := os.ReadFile(out)
	require.NoError(t, err)
	return string(audio)
}

func TestLanguage_SpeakScript_RussianTextIsSpokenWithARussianVoice(t *testing.T) {
	audio := speakScript(t, "ru", "Запуск завершён")

	require.Contains(t, audio, "voice=ru_RU-")
}

func TestLanguage_SpeakScript_RussianVoiceSettingIsUsedForRussian(t *testing.T) {
	audio := speakScript(t, "ru", "Запуск завершён", "--voice-ru", "ru_RU-denis-medium")

	require.Contains(t, audio, "voice=ru_RU-denis-medium;")
}

func TestLanguage_SpeakScript_AnyOtherLanguageKeepsTheEnglishVoice(t *testing.T) {
	for _, language := range []string{"en", "de", ""} {
		audio := speakScript(t, language, "The run is done.", "--voice-ru", "ru_RU-denis-medium")

		require.Contains(t, audio, "voice=en_US-lessac-medium;", "language %q", language)
	}
}

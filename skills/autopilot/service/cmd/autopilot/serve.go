package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"bufio"
	"io"
	"maps"
	"math"
	"net/http"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/antigravity"
	"github.com/sadensmol/autopilot/internal/channel"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	controllertelegram "github.com/sadensmol/autopilot/internal/controller/telegram"
	controllertestpage "github.com/sadensmol/autopilot/internal/controller/testpage"
	controllerwhatsapp "github.com/sadensmol/autopilot/internal/controller/whatsapp"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/opencode"
	"github.com/sadensmol/autopilot/internal/proc"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/shell"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/telegram"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/sadensmol/autopilot/internal/tunnel"
	"github.com/sadensmol/autopilot/internal/usecase"
	"github.com/sadensmol/autopilot/internal/voice"
	"github.com/sadensmol/autopilot/internal/whatsapp"
)

// serve loads the configuration, runs the start checks and listens to Slack until ctx ends.
// It refuses to start, naming the failing key, name or file.
func serve(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	settingsDir := fs.String("settings", "", "settings folder (.workspace/autopilot)")
	socketFlag := fs.String("agterm-socket", "", "agterm control socket (default: AGTERM_SOCKET of the environment)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *settingsDir == "" {
		fmt.Fprintln(stderr, "usage: autopilot serve --settings <dir>")
		return exitUsage
	}
	agtermSocket := *socketFlag
	if agtermSocket == "" {
		agtermSocket = os.Getenv("AGTERM_SOCKET")
	}
	if agtermSocket == "" {
		fmt.Fprintln(stderr, "autopilot serve: the agterm socket is missing: pass --agterm-socket or set AGTERM_SOCKET")
		return exitUsage
	}
	scrubAgtermEnv()
	if err := runServe(ctx, *settingsDir, agtermSocket); err != nil {
		if errors.Is(err, errRestartRequested) {
			fmt.Fprintln(stderr, "autopilot serve: restarting on request")
			return exitRestart
		}
		fmt.Fprintf(stderr, "autopilot serve: %v\n", err)
		if errors.Is(err, socket.ErrAlreadyRunning) {
			return exitAlreadyRunning
		}
		return exitError
	}
	return exitOK
}

func runServe(ctx context.Context, settingsDir, agtermSocket string) error {
	// log.Ctx returns a disabled logger for a context without one, so every log.Ctx line would be dropped
	ctx = log.Logger.WithContext(ctx)
	ctx, stopServe := context.WithCancelCause(ctx)
	defer stopServe(nil)
	settings, registry, err := loadConfig(settingsDir)
	if err != nil {
		return err
	}
	// the socket's exclusive lock is the one-serve-per-folder guard; it comes first, so a second serve
	// stops before it opens the store or starts a loop
	mux := socket.NewMux()
	server, err := socket.NewServer(filepath.Join(settings.WorkspaceFolder, ".workspace", "autopilot", socket.FileName), mux)
	if err != nil {
		return err
	}
	serving := false
	defer func() {
		if serving {
			return
		}
		if err := server.Close(); err != nil {
			log.Error().Err(err).Msg("cannot close the socket of a serve that never served")
		}
	}()
	db, err := repository.Open(ctx, filepath.Join(settingsDir, repository.DBFileName))
	if err != nil {
		return err
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Error().Err(err).Msg("cannot close the store")
		}
	}()

	mux.Register(socket.VerbPing, socket.PingHandler)
	projects := config.NewProjectStore(registry)
	for _, level := range projects.Priorities() {
		if level.Problem != "" {
			log.Warn().Ctx(ctx).Msgf("project %s priority retained at %s: %s (source %s)", level.Project, level.Priority, level.Problem, level.Source)
		}
	}
	mux.Register(socket.VerbRuns, socket.NewRunsHandler(repository.NewRun(db), projects))
	mux.Register(socket.VerbProjectPriority, socket.NewProjectPriorityHandler(projects))
	api := slack.New(settings.SlackBotToken, slack.OptionAppLevelToken(settings.SlackAppToken))
	poster := slackpost.NewPoster(api)
	mux.Register(socket.VerbChannelHistory, socket.NewChannelHistoryHandler(poster, registry))
	// the router sends each line to the transport of its channel and copies the run events to the WhatsApp groups
	var waClient *whatsapp.Client
	var waGroups socket.IWhatsAppGroups
	if settings.WhatsApp.Enabled() {
		waClient = whatsapp.NewClient(whatsapp.ClientData{GraphURL: settings.WhatsApp.GraphURL, PhoneNumberID: settings.WhatsApp.PhoneNumberID,
			Token: settings.WhatsAppAccessToken})
		waGroups = usecase.NewWhatsAppGroups(usecase.WhatsAppGroupsData{Client: waClient, Registry: registry, Sleep: sleepContext, Now: timeNow})
	}
	mux.Register(socket.VerbWhatsAppGroup, socket.NewWhatsAppGroupHandler(waGroups))
	channelMessages := repository.NewChannelMessage(db)
	router := channel.NewRouter(channel.RouterData{Slack: poster, WhatsApp: waClient, Messages: channelMessages, Registry: registry,
		ConvertAudio: settings.WhatsApp.ConvertAudio, EventTemplate: settings.WhatsApp.EventTemplate, Now: timeNow})
	linearClient := linear.NewClient(linear.DefaultEndpoint, settings.LinearAPIKey, nil)
	agtermClient := agterm.New("agtermctl", agtermSocket).WithSettingsDir(settingsDir)
	var quotaGate atomic.Pointer[usecase.QuotaWatch]
	quotaReady := func(ctx context.Context, stop usecase.QuotaStop) (bool, error) {
		if w := quotaGate.Load(); w != nil {
			return w.Ready(ctx, stop)
		}
		return true, nil
	}
	// the control room's waiter takes the lines of a higher project first, one at a time: nothing is typed into it
	controlQueue := usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: registry.AgtermWorkspace,
		Sessions:        agtermClient,
		Projects:        projects,
		QuotaReady:      quotaReady,
		ClaudeTokens: func(session string) (int, error) {
			return transcript.ClaudeTokens(claudeProjects(), session)
		},
		AntigravityTokens: func(conversation string) (int, error) {
			// a waiter that runs outside agy names no conversation: the control room's hook wrote it to the settings
			if conversation == "" {
				var err error
				if conversation, err = transcript.ReadAntigravitySessionFile(filepath.Join(settingsDir, domain.AntigravitySessionFile)); err != nil {
					return 0, err
				}
			}
			return transcript.AntigravityTokens(antigravityBrain(), conversation)
		},
		Tick:            controlQueueTick,
		Now:             timeNow,
	})
	closes := usecase.NewCardCloses(usecase.CardClosesData{Retries: repository.NewCardCloseRetry(db), Control: controlQueue, Now: timeNow})
	poster.GateCardCloses(closes)
	controlCtx, stopControl := context.WithCancel(ctx)
	controlDone := make(chan struct{})
	go func() { controlQueue.Run(controlCtx); close(controlDone) }()
	defer func() { stopControl(); <-controlDone }()
	postDeploy := usecase.NewPostDeploy(usecase.PostDeployData{Dir: filepath.Join(settingsDir, "post-deploy"), Registry: registry, Control: controlQueue, Now: timeNow})
	postDeployCtx, stopPostDeploy := context.WithCancel(ctx)
	postDeployDone := make(chan struct{})
	go func() { postDeploy.Run(postDeployCtx); close(postDeployDone) }()
	defer func() { stopPostDeploy(); <-postDeployDone }()
	mux.Register(socket.VerbPostDeploy, socket.NewPostDeployHandler(postDeploy, false))
	mux.Register(socket.VerbPostDeployDone, socket.NewPostDeployHandler(postDeploy, true))
	runInbox := usecase.NewRunInbox(usecase.RunInboxData{
		Projects:   projects,
		Runs:       repository.NewRun(db),
		Sessions:   agtermClient,
		QuotaReady: quotaReady,
		Tick:       controlQueueTick,
		Now:        timeNow,
	})
	inboxCtx, stopInbox := context.WithCancel(ctx)
	inboxDone := make(chan struct{})
	go func() { runInbox.Run(inboxCtx); close(inboxDone) }()
	defer func() { stopInbox(); <-inboxDone }()
	mux.Register(socket.VerbInbox, socket.NewInboxHandler(controlQueue, runInbox))
	mux.Register(socket.VerbFault, socket.NewFaultHandler(repository.NewRun(db), controlQueue))
	starterCtx, stopStarter := context.WithCancel(ctx)
	fixtureStore := repository.NewFixture(db)
	starter := usecase.NewRunStarter(usecase.RunStarterData{
		FixtureBranch: fixtureStore.Branch,
		WorkspaceFolder:  settings.WorkspaceFolder,
		Registry:         registry,
		Projects:         projects,
		RepoPath:         settings.RepoPath,
		AgtermWorkspace:  registry.AgtermWorkspace,
		OwnerID:          settings.Owner.SlackUserID,
		Linear:           linearClient,
		Slack:            poster,
		Runs:             repository.NewRun(db),
		Requests:         repository.NewIntakeRequest(db),
		Worktrees:        git.New(),
		Sessions:         agtermClient,
		Inbox:            runInbox,
		Blockers:         linearClient.BlockersOf,
		Waits:            repository.NewWait(db),
		Now:              timeNow,
		Background:       starterCtx,
		PollInterval:     startPollInterval,
		RealizedAttempts: realizedAttempts,
		DialogAttempts:   dialogAttempts,
		ClaudeProjects:   claudeProjects(),
		NewID:            uuid.NewString,
		OpenCodeSession:  transcript.OpenCodeSession,
		ControlProvider:  func() (string, error) { return controlProvider(settingsDir) },
		ControlModel:     func() (string, error) { return controlModel(settingsDir) },
		SignedIn:         opencode.SignedIn,
		AntigravityBrain: antigravityBrain(),
		EvaluateHarness:  runModelEval,
	})
	defer func() {
		// the watches end with starterCtx; a serve that fails earlier must stop them before the store closes
		stopStarter()
		starter.Wait()
	}()
	speech := voice.New(voice.Commands{Transcribe: settings.Voice.Transcribe, Speak: settings.Voice.Speak})
	voiceReplies := usecase.NewVoiceReplies()
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("cannot find the home folder for the test slot: %w", err)
	}
	testSlots := testslot.New(filepath.Join(home, testSlotFolder))
	ghClient := gh.New("gh", ghTimeout)
	reviewCtx, stopReviews := context.WithCancel(ctx)
	reviews := usecase.NewDocumentReviews(usecase.DocumentReviewsData{
		Dir: filepath.Join(settingsDir, "document-reviews"), Workspace: registry.AgtermWorkspace,
		Registry: registry, Runs: repository.NewRun(db), Slots: testSlots, GH: ghClient, Slack: poster,
		Waker: starter, Bin: "plannotator", Background: reviewCtx, Events: repository.NewDocumentReviewEvent(db),
		OpenTunnel: func(ctx context.Context, origin string) (string, error) {
			quick, err := tunnel.Open(ctx, "cloudflared", origin, tunnelWait)
			return quick.URL, err
		},
		OpenLink: func(ctx context.Context, origin string) (usecase.ReviewLink, error) {
			quick, err := tunnel.Open(ctx, "cloudflared", origin, tunnelWait)
			return usecase.ReviewLink{URL: quick.URL, Closed: quick.Ended}, err
		},
	})
	reviewsDone := make(chan struct{})
	go func() { reviews.Run(reviewCtx); close(reviewsDone) }()
	defer func() { stopReviews(); <-reviewsDone }()
	asks := usecase.NewAsk(usecase.AskData{
		Channels:     router,
		OwnerID:      settings.Owner.SlackUserID,
		Registry:     registry,
		Linear:       linearClient,
		Slack:        poster,
		Runs:         repository.NewRun(db),
		Asks:         repository.NewAsk(db),
		Sessions:     agtermClient,
		Waker:        starter,
		VoiceReplies: voiceReplies,
		Reviews:      reviews,
		Now:          timeNow,
		Sleep:        sleepContext,
	})
	hostWaits := repository.NewHostWait(db)
	mux.Register(socket.VerbTell, socket.NewTellHandler(starter, hostWaits))
	mux.Register(socket.VerbHostWait, socket.NewHostWaitHandler(repository.NewRun(db), hostWaits, timeNow))
	mux.Register(socket.VerbAsk, socket.NewAskHandler(asks))
	mux.Register(socket.VerbAskWait, socket.NewAskWaitHandler(asks))
	status := usecase.NewStatus(usecase.StatusData{
		Channels:     router,
		Projects:     projects,
		Registry:     registry,
		LoopCap:      settings.LoopCap,
		Linear:       linearClient,
		Slack:        poster,
		Runs:         repository.NewRun(db),
		Asks:         repository.NewAsk(db),
		Guard:        asks,
		Waker:        starter,
		Verdicts:     repository.NewVerdict(db),
		Review:       nativeActivity().VerifyReview,
		Git:          git.New(),
		Control:      controlQueue,
		Voice:        speech,
		Audio:        poster,
		VoiceReplies: voiceReplies,
		Now:          timeNow,
	})
	steps := socket.NewSteps()
	harnessSwitcher := usecase.NewHarnessSwitcher(usecase.HarnessSwitcherData{
		Starter:         starter,
		SettingsDir:     settingsDir,
		WorkspaceFolder: settings.WorkspaceFolder,
		AgtermWorkspace: registry.AgtermWorkspace,
		Runs:            repository.NewRun(db),
		Steps:           steps,
		Guard:           asks,
		Sessions:        agtermClient,
		SignedIn:        opencode.SignedIn,
		EvaluateHarness: runModelEval,
		RecordSwitch:    recordSwitchLedger,
		Now:             timeNow,
	})
	mux.Register(socket.VerbSwitchHarness, socket.NewSwitchHarnessHandler(harnessSwitcher))
	quotaWatch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		AgtermWorkspace: registry.AgtermWorkspace,
		Location:        registry.Timezone,
		Runs:            repository.NewRun(db),
		Steps:           steps,
		Sessions:        agtermClient,
		Control:         controlQueue,
		Waker:           starter,
		MarkExhausted:   markQuotaExhaustedCache,
		AutoSwitch: func(ctx context.Context, key domain.IssueKey, reason string) (bool, error) {
			res, err := harnessSwitcher.Switch(ctx, usecase.SwitchHarnessData{
				Key:     key,
				Auto:    true,
				Trigger: "quota",
				Reason:  reason,
			})
			return res.Switched, err
		},
		Usage: func(ctx context.Context) (antigravity.Quota, error) {
			return antigravity.Usage(ctx, "")
		},
		OpenAIReset: func(ctx context.Context) (time.Time, error) {
			dbPath, err := openCodeDBPath()
			if err != nil {
				return time.Time{}, err
			}
			return opencode.OpenAIUsage{DB: dbPath, Endpoint: opencode.ChatGPTUsageURL, Client: http.DefaultClient}.Reset(ctx)
		},
		// a direct message reaches the owner when the control room is on the used-up provider
		Alert: func(ctx context.Context, text string) error {
			_, err := poster.Post(ctx, settings.Owner.SlackUserID, text)
			return err
		},
		Tick:  quotaTick,
		Now:   timeNow,
		Sleep: sleepContext,
	})
	quotaGate.Store(quotaWatch)
	quotaCtx, stopQuota := context.WithCancel(ctx)
	quotaDone := make(chan error, 1)
	go func() { quotaDone <- quotaWatch.Run(quotaCtx) }()
	defer func() {
		stopQuota()
		if err := <-quotaDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("quota watch stopped with an error")
		}
	}()
	resourceWatch := usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: domain.ResourceLimits{
			MemoryCriticalPercent: settings.Resources.MemoryCriticalPercent,
			MemoryHighPercent:     settings.Resources.MemoryHighPercent,
			MemoryResumePercent:   settings.Resources.MemoryResumePercent,
			LoadHigh:              settings.Resources.LoadHigh,
			LoadResume:            settings.Resources.LoadResume,
		},
		ResumeTicks: settings.Resources.ResumeTicks,
		Tick:        resourceTick,
		MeterTick:   meterTick,
		Projects:    projects,
		Sampler:     proc.New(),
		Processes:   proc.New(),
		ProcessControl: proc.NewSystemProcessControl(),
		StopJournal: repository.NewStopJournal(settingsDir),
		Runs:        repository.NewRun(db),
		Waker:       starter,
		Tests:       testSlots,
		Steps:       steps,
		Sessions:    agtermClient,
		Guard:       asks,
		Status:      status,
		Asides:      repository.NewRun(db),
		Location:    registry.Timezone,
		Now:         timeNow,
		Sleep:       sleepContext,
	})
	if err := resourceWatch.RecoverStopped(ctx); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("startup stop recovery needs another attempt")
	}
	asks.UseAsides(resourceWatch)
	mux.Register(socket.VerbAside, socket.NewAsideHandler(resourceWatch, timeNow))
	mux.Register(socket.VerbAsideEnd, socket.NewAsideEndHandler(resourceWatch))
	mux.Register(socket.VerbStatus, socket.PlanningStatus(resourceWatch,
		socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewStatusHandler(status))))
	steps.OnCalledOff(func(keys []domain.IssueKey) {
		for _, key := range keys {
			if err := starter.Deliver(ctx, key, fmt.Sprintf("autopilot resumed %s: continue the run", key)); err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot resume run %s after a restart was called off", key)
			}
		}
	})
	testReplies := new(startingIntake)
	mux.Register(socket.VerbRestart, socket.NewRestartHandler(socket.RestartData{
		Steps:     steps,
		Tests:     testSlots,
		Messages:  testReplies,
		Workspace: registry.AgtermWorkspace,
		Limit:     restartDrainLimit,
		Restart: func() {
			// the answer reaches the caller before serve stops and closes its connections
			time.AfterFunc(restartAnswerGrace, func() { stopServe(errRestartRequested) })
		},
	}))
	mux.Register(socket.VerbResume, socket.NewResumeHandler(status))
	mux.Register(socket.VerbPost, socket.NewPostHandler(status))
	gates := usecase.NewGate(usecase.GateData{
		Migrations: repository.NewProofMigration(db),
		MigrationAudits: nativeActivity().VerifyProofMigrationAudits,
		MigrationApproval: nativeActivity().VerifyProofMigrationApproval,
		OwnerAsks: repository.NewAsk(db),
		Fixtures: fixtureStore,
		FixtureGit: git.New(),
		Review: nativeActivity().VerifyReview,
		Guard: asks,
		Audits: nativeActivity().VerifyAudits,
		Registry: registry,
		Runs:     repository.NewRun(db),
		Verdicts: repository.NewVerdict(db),
		Checker:  gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: time.Duration(settings.GateTimeoutMinutes) * time.Minute}),
		Now:      timeNow,
	})
	detached := socket.NewDetached(ctx, repository.NewRun(db), detachedRunCheck)
	mux.Register(socket.VerbRed, socket.RecordPausedAnswers(steps, timeNow, detached.Wrap(socket.InitialProofStage(status, repository.NewRun(db),
		socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewRedHandler(gates))))))
	mux.Register(socket.VerbFixtureAccept, socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewFixtureHandler(gates)))
	mux.Register(socket.VerbProofMigrationState, socket.NewProofMigrationHandler(gates))
	mux.Register(socket.VerbProofMigrationReserve, socket.PauseGuard(repository.NewRun(db), asks, timeNow, socket.NewProofMigrationHandler(gates)))
	mux.Register(socket.VerbProofMigrationAccept, socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewProofMigrationHandler(gates)))
	mux.Register(socket.VerbProofMigrationReview, socket.PauseGuard(repository.NewRun(db), asks, timeNow, socket.NewProofMigrationHandler(gates)))
	for _, verb := range []string{socket.VerbFixtureReplace, socket.VerbFixturePrepare, socket.VerbFixtureReview} {
		mux.Register(verb, socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewFixtureGenerationHandler(gates)))
	}
	mux.Register(socket.VerbGate, socket.RecordPausedAnswers(steps, timeNow, detached.Wrap(socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewGateHandler(gates)))))
	mux.Register(socket.VerbManualPolicyRefresh, socket.QALane(resourceWatch, steps, repository.NewRun(db), asks, timeNow, socket.NewManualPolicyHandler(gates)))
	pageURL, appURLs := openTunnels(ctx, settings, registry)
	testPages := usecase.NewLiveTestPages(pageURL, registry)
	mux.Register(socket.VerbPRReview, socket.NewDocumentReviewHandler(reviews, true))
	mux.Register(socket.VerbPRReviewStatus, socket.NewDocumentReviewHandler(reviews, false))
	mux.Register(socket.VerbLocalReview, socket.NewLocalReviewHandler(reviews, false))
	mux.Register(socket.VerbLocalReviewCheck, socket.NewLocalReviewHandler(reviews, true))
	mux.Register(socket.VerbLocalReviewStatus, socket.NewDocumentReviewHandler(reviews, false))
	mux.Register(socket.VerbLocalReviewStop, socket.NewLocalReviewStopHandler(reviews))
	runFolders := filepath.Join(settings.WorkspaceFolder, domain.RunsFolder)
	mux.Register(socket.VerbLocalReviewAdopt, socket.OutsideRunFolders(proc.New(), runFolders, socket.NewNativeReviewAdoptHandler(reviews)))
	mux.Register(socket.VerbLocalReviewApprove, socket.OutsideRunFolders(proc.New(), runFolders, socket.NewThreadReviewApproveHandler(reviews)))
	prTest := usecase.NewPRTest(usecase.PRTestData{
		Channels:        router,
		Cleanup:         testCleanup,
		Workspace:       registry.AgtermWorkspace,
		WorkspaceFolder: settings.WorkspaceFolder,
		Registry:        registry,
		RepoPath:        settings.RepoPath,
		Git:             git.New(),
		GH:              ghClient,
		Reviews:         reviews,
		Shell:           shell.New(),
		Slots:           testSlots,
		Priority:        resourceWatch,
		Slack:           poster,
		OwnerID:         settings.Owner.SlackUserID,
		TestPages:       testPages,
		Runs:            repository.NewRun(db),
		HTTP:            &http.Client{Timeout: testProbeTimeout},
		AppURLs:         appURLs,
		FreeMemory:      memAvailable,
		Background:      ctx,
		Timeout:         testTimeout,
		PollInterval:    testPollInterval,
		Sleep:           sleepContext,
		Now:             timeNow,
		Control:         controlQueue,
	})
	defer prTest.Wait()
	expiryCtx, stopExpiry := context.WithCancel(ctx)
	expiryDone := make(chan error, 1)
	go func() { expiryDone <- prTest.RunExpiry(expiryCtx) }()
	defer func() {
		stopExpiry()
		if err := <-expiryDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("test expiry watch stopped with an error")
		}
	}()
	mux.Register(socket.VerbPRTest, socket.NewPRTestHandler(prTest))
	mux.Register(socket.VerbTestStop, socket.NewTestStopHandler(prTest))
	prMerge := usecase.NewPRMerge(usecase.PRMergeData{
		FixtureCheck: gates.RequireCurrentGate,
		Registry:     registry,
		Verdicts:  repository.NewVerdict(db),
		Reviews:   reviews,
		GH:        ghClient,
		OwnerID:   settings.Owner.SlackUserID,
		Slack:     poster,
		Runs:      repository.NewRun(db),
		TestPages: testPages,
		After:     func(d time.Duration, f func()) { time.AfterFunc(d, f) },
		Now:       timeNow,
	})
	mux.Register(socket.VerbMerge, socket.NewMergeRequestHandler(prMerge))
	prOpen := usecase.NewPROpen(usecase.PROpenData{
		Channels:     router,
		FixtureCheck: gates.RequireCurrentGate,
		Reviews:   reviews,
		Registry:  registry,
		GH:        ghClient,
		OwnerID:   settings.Owner.SlackUserID,
		Slack:     poster,
		Runs:      repository.NewRun(db),
		Verdicts:  repository.NewVerdict(db),
		Guard:     asks,
		TestPages: testPages,
		Tests:     prTest,
		Merger:    prMerge,
		Now:       timeNow,
	})
	mux.Register(socket.VerbRework, socket.NewReworkHandler(prOpen))
	mux.Register(socket.VerbPR, socket.NewPRHandler(prOpen))
	mux.Register(socket.VerbStackBase, socket.NewStackBaseHandler(usecase.NewStack(usecase.StackData{Registry: registry, Runs: repository.NewRun(db), GH: ghClient})))
	mux.Register(socket.VerbManual, socket.NewManualHandler(prOpen))
	heartbeat := usecase.NewHeartbeat(usecase.HeartbeatData{
		Registry: registry,
		Quiet:    time.Duration(settings.HeartbeatMinutes) * time.Minute,
		Tick:     heartbeatTick,
		Linear:   linearClient,
		Runs:     repository.NewRun(db),
		Asks:     repository.NewAsk(db),
		Guard:    asks,
		Sessions: agtermClient,
		Now:      timeNow,
		Sleep:    sleepContext,
	})
	if err := heartbeat.RefreshIssueCreatedAt(ctx); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot backfill tracker issue creation dates at startup; heartbeat will retry")
	}
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan error, 1)
	go func() { heartbeatDone <- heartbeat.Run(heartbeatCtx) }()
	defer func() {
		// the loop ends with ctx; a serve that fails earlier must still stop it before the store closes
		stopHeartbeat()
		if err := <-heartbeatDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("heartbeat stopped with an error")
		}
	}()

	resourceCtx, stopResource := context.WithCancel(ctx)
	resourceDone := make(chan error, 1)
	go func() { resourceDone <- resourceWatch.Run(resourceCtx) }()
	defer func() {
		// the loop lets every frozen run go on when it ends, so it must end before the store closes
		stopResource()
		if err := <-resourceDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("resource watch stopped with an error")
		}
	}()

	if settings.TestPage.Listen != "" {
		testPageCtx, stopTestPage := context.WithCancel(ctx)
		testPageDone := make(chan error, 1)
		go func() {
			testPageDone <- controllertestpage.Serve(testPageCtx, settings.TestPage.Listen, controllertestpage.Handler(prTest))
		}()
		defer func() {
			stopTestPage()
			if err := <-testPageDone; err != nil {
				log.Error().Err(err).Msg("test page stopped with an error")
			}
		}()
	}
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{
		TestFix: func(ctx context.Context, key domain.IssueKey, diagnose bool) (string, error) {
			intake := testReplies.intake.Load()
			if intake == nil { return "", errors.New("test intake is still starting") }
			return intake.ReconcileTestFix(ctx, key, diagnose)
		},
		Runs:   repository.NewRun(db),
		Slack:  poster,
		GH:     ghClient,
		Guard:  asks,
		Now:    timeNow,
		Closes: closes,
	})
	mux.Register(socket.VerbCardsReconcile, socket.NewCardReconciliationHandler(cards))
	prWatch := usecase.NewPRWatch(usecase.PRWatchData{
		Verdicts:   repository.NewVerdict(db),
		Channels:   router,
		Cards:      cards,
		PostDeploy: postDeploy,
		Reviews:   reviews,
		Registry:  registry,
		Interval:  time.Duration(settings.PRPollMinutes) * time.Minute,
		Linear:    linearClient,
		OwnerID:   settings.Owner.SlackUserID,
		Slack:     poster,
		Runs:      repository.NewRun(db),
		Asks:      asks,
		Sessions:  agtermClient,
		Waker:     starter,
		GH:        ghClient,
		Worktrees: git.New(),
		RepoPath:  settings.RepoPath,
		Guard:     asks,
		Tests:     prTest,
		Now:       timeNow,
		Sleep:     sleepContext,
	})
	canceller := usecase.NewCanceller(usecase.CancellerData{
		Channels: router,
		Registry: registry,
		Linear:   linearClient,
		Slack:    poster,
		Runs:     repository.NewRun(db),
		Asks:     asks,
		Sessions: agtermClient,
		Guard:    asks,
		Pauses:   resourceWatch,
		Now:      timeNow,
	})
	mux.Register(socket.VerbComment, socket.NewCommentHandler(usecase.NewCommenter(usecase.CommenterData{
		Linear: linearClient,
		Runs:   repository.NewRun(db),
	})))
	mux.Register(socket.VerbSubtask, socket.NewSubtaskHandler(usecase.NewSubtasker(usecase.SubtaskerData{
		Linear: linearClient,
		Runs:   repository.NewRun(db),
	})))
	mux.Register(socket.VerbCancel, socket.NewCancelHandler(canceller))
	mux.Register(socket.VerbFinish, socket.NewFinishHandler(usecase.NewFinisher(usecase.FinisherData{
		Channels: router,
		Registry: registry,
		Linear:   linearClient,
		Slack:    poster,
		Runs:     repository.NewRun(db),
		Asks:     asks,
		Sessions: agtermClient,
		Guard:    asks,
		Git:      git.New(),
		Now:      timeNow,
	})))
	mux.Register(socket.VerbTestAnswer, socket.NewTestAnswerHandler(testReplies))
	mux.Register(socket.VerbTestBug, socket.NewTestBugHandler(testReplies))
	mux.Register(socket.VerbRequestAnswer, socket.NewRequestAnswerHandler(testReplies))
	mux.Register(socket.VerbRequestTest, socket.NewRequestTestHandler(testReplies))
	mux.Register(socket.VerbRequestTestRetry, socket.NewRequestTestRetryHandler(testReplies))
	mux.Register(socket.VerbRequestIssue, socket.NewRequestIssueHandler(testReplies))
	mux.Register(socket.VerbRequestIssues, socket.NewRequestIssuesHandler(testReplies))
	mux.Register(socket.VerbIssue, socket.NewIssueHandler(testReplies))
	mux.Register(socket.VerbRequestReopen, socket.NewRequestReopenHandler(testReplies))
	mux.Register(socket.VerbBugCorrect, socket.NewBugCorrectionHandler(testReplies))
	mux.Register(socket.VerbStart, socket.NewStartHandler(testReplies))
	mux.Register(socket.VerbPriority, socket.NewPriorityHandler(usecase.NewRunPriority(usecase.RunPriorityData{
		Linear: linearClient,
		Runs:   repository.NewRun(db),
		Now:    timeNow,
	})))
	relation := usecase.NewRelation(linearClient)
	mux.Register(socket.VerbRelate, socket.NewRelateHandler(relation))
	mux.Register(socket.VerbIssueNew, socket.NewIssueNewHandler(testReplies, relation))
	mux.Register(socket.VerbFix, socket.NewFixHandler(usecase.NewFixMerge(usecase.FixMergeData{
		Registry: registry,
		GH:       ghClient,
		Slack:    poster,
		Runs:     repository.NewRun(db),
		Now:      timeNow,
		Sleep:    sleepContext,
	})))
	prWatchCtx, stopPRWatch := context.WithCancel(ctx)
	prWatchDone := make(chan error, 1)
	go func() { prWatchDone <- prWatch.Run(prWatchCtx) }()
	defer func() {
		// the loop ends with ctx; a serve that fails earlier must still stop it before the store closes
		stopPRWatch()
		if err := <-prWatchDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("PR watch stopped with an error")
		}
	}()
	deployWatch := usecase.NewDeployWatch(usecase.DeployWatchData{
		Channels:   router,
		PostDeploy: postDeploy,
		Registry:        registry,
		Interval:        time.Duration(settings.PRPollMinutes) * time.Minute,
		Linear:          linearClient,
		Slack:           poster,
		Runs:            repository.NewRun(db),
		GH:              ghClient,
		Checks:          shell.New(),
		AgtermWorkspace: registry.AgtermWorkspace,
		Sessions:        agtermClient,
		Control:         controlQueue,
		Tests:           testReplies,
		Now:             timeNow,
		Sleep:           sleepContext,
	})
	deployWatchCtx, stopDeployWatch := context.WithCancel(ctx)
	deployWatchDone := make(chan error, 1)
	go func() { deployWatchDone <- deployWatch.Run(deployWatchCtx) }()
	defer func() {
		// the loop ends with ctx; a serve that fails earlier must still stop it before the store closes
		stopDeployWatch()
		if err := <-deployWatchDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("deploy watch stopped with an error")
		}
	}()

	serving = true
	socketCtx, stopSocket := context.WithCancel(ctx)
	socketDone := make(chan error, 1)
	go func() { socketDone <- server.Serve(socketCtx) }()
	defer func() {
		// Serve ends when ctx ends; a run that stops earlier must still close and unlink the socket
		stopSocket()
		if err := <-socketDone; err != nil {
			log.Error().Err(err).Msg("socket server stopped with an error")
		}
	}()

	served, err := usecase.StartChecks(ctx, linearClient, poster, registry)
	if err != nil {
		return err
	}
	auth, err := api.AuthTestContext(ctx)
	if err != nil {
		return fmt.Errorf("slack auth check: %w", err)
	}
	if key := workspaceKey(auth.URL); key != strings.ToLower(registry.Slack.Workspace) {
		return fmt.Errorf("slack start check: bot workspace %q, configured slack.workspace %q", key, registry.Slack.Workspace)
	}
	if err := prMerge.RefreshCards(ctx); err != nil {
		log.Warn().Err(err).Msg("cannot refresh the open PR cards")
	}
	// after the refresh, which draws a PR card without its running test; in the background, as it waits for a tunnel
	resumed := make(chan struct{})
	go func() {
		defer close(resumed)
		prTest.Resume(ctx, served)
	}()
	defer func() { <-resumed }()

	board := usecase.NewBoard(usecase.BoardData{
		Linear: linearClient,
		Slack:  router,
		Runs:   repository.NewRun(db),
		Waits:  repository.NewWait(db),
		Asks:   repository.NewAsk(db),
		Tests:  prTest,
		Merger: prMerge,
		Now:    timeNow,
	})
	// lines for a Telegram request go to its chat; every other line goes through the router, as without Telegram
	chatPoster := usecase.ChatSlack{ISlack: router, ConvertAudio: settings.Telegram.ConvertAudio}
	telegramChats := map[domain.TelegramChat]config.Project{}
	var telegramClient *telegram.Client
	for _, product := range served {
		if product.TelegramChat != 0 {
			telegramChats[product.TelegramChat] = product
		}
	}
	switch {
	case settings.Telegram.Enabled():
		telegramClient = telegram.NewClient(telegram.DefaultEndpoint, settings.TelegramBotToken, nil)
		chatPoster.Telegram = telegramClient
		if speech.Enabled() && len(settings.Telegram.ConvertAudio) == 0 {
			log.Warn().Msg("telegram.convert_audio is not set in config.yaml: each voice answer in Telegram fails with one line, and its text still comes")
		}
	case len(telegramChats) > 0:
		log.Warn().Msgf("%d project(s) name a telegram_chat_id, but TELEGRAM_BOT_TOKEN is not set in secrets.env: Telegram is off", len(telegramChats))
		telegramChats = nil
	}
	intake := usecase.NewIntake(usecase.IntakeData{
		Channels:        router,
		BotUserID:       auth.UserID,
		Registry:        registry,
		ChannelProducts: withWhatsApp(served, settings.WhatsApp.Enabled()),
		TelegramChats:   telegramChats,
		RepoPath:        settings.RepoPath,
		Linear:          linearClient,
		Slack:           chatPoster,
		Runs:            repository.NewRun(db),
		Requests:        repository.NewIntakeRequest(db),
		Waits:           repository.NewWait(db),
		Starter:         starter,
		Replies:         asks,
		Tests:           prTest,
		TestSlots:       testSlots,
		Board:           board,
		Usable:          profile.Usable,
		AgtermWorkspace: registry.AgtermWorkspace,
		Sessions:        agtermClient,
		Control:         controlQueue,
		FilesDir:        filepath.Join(settingsDir, testReplyFolder),
		Voice:           speech,
		VoiceReplies:    voiceReplies,
		Now:             timeNow,
	})
	testReplies.intake.Store(intake)
	waits := usecase.NewWaits(usecase.WaitsData{
		Linear:  linearClient,
		Waits:   repository.NewWait(db),
		Starter: intake,
		Slack:   usecase.ChatSlack{ISlack: poster, Telegram: chatPoster.Telegram, ConvertAudio: chatPoster.ConvertAudio},
		Tick:    waitTick,
		Now:     timeNow,
		Sleep:   sleepContext,
	})
	waitsCtx, stopWaits := context.WithCancel(ctx)
	waitsDone := make(chan error, 1)
	go func() { waitsDone <- waits.Run(waitsCtx) }()
	defer func() {
		stopWaits()
		if err := <-waitsDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("the wait check stopped with an error")
		}
	}()
	boardWatch := usecase.NewBoardWatch(usecase.BoardWatchData{
		Linear:     linearClient,
		Runs:       repository.NewRun(db),
		Waits:      repository.NewWait(db),
		Starter:    intake,
		Projects:   registry.Projects,
		Priorities: projects,
		Tick:       waitTick,
		Now:        timeNow,
		Sleep:      sleepContext,
	})
	boardCtx, stopBoard := context.WithCancel(ctx)
	boardDone := make(chan error, 1)
	go func() { boardDone <- boardWatch.Run(boardCtx) }()
	defer func() {
		stopBoard()
		if err := <-boardDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("the board watch stopped with an error")
		}
	}()
	marks := usecase.NewTestMarks(usecase.TestMarksData{
		Workspace: registry.AgtermWorkspace,
		Slots:     testSlots,
		Runs:      repository.NewRun(db),
		Slack:     poster,
		File:      filepath.Join(settingsDir, testMarksFile),
		Tick:      testMarksTick,
		Sleep:     sleepContext,
	})
	marksCtx, stopMarks := context.WithCancel(ctx)
	marksDone := make(chan error, 1)
	go func() { marksDone <- marks.Run(marksCtx) }()
	defer func() {
		stopMarks()
		if err := <-marksDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("the test marks stopped with an error")
		}
	}()
	channelIDs := make([]string, 0, len(served))
	for id := range served {
		channelIDs = append(channelIDs, id)
	}
	// Slack sends nothing again that it sent while the service was down: the service reads it when it is back
	missed := usecase.NewMissed(usecase.MissedData{
		Slack:      poster,
		Requests:   repository.NewIntakeRequest(db),
		Intake:     intake,
		ChannelIDs: channelIDs,
		File:       filepath.Join(settingsDir, heardFile),
		Tick:       missedTick,
		Now:        timeNow,
	})
	go missed.Run(ctx)
	handler := controllerslack.NewHandler(ctx, controllerslack.HandlerData{
		Connection: missed,
		OwnerID:    settings.Owner.SlackUserID,
		ChannelIDs: channelIDs,
		Intake:     intake,
		Canceller:  canceller,
		Merger:     prMerge,
		Tester:     prTest,
		Board:      board,
		Reviewer:   reviews,
	})
	starter.ReviveStuck(ctx, served)
	if settings.WhatsApp.Enabled() {
		webhook := controllerwhatsapp.NewHandler(ctx, controllerwhatsapp.HandlerData{
			AppSecret:         settings.WhatsAppAppSecret,
			VerifyToken:       settings.WhatsAppVerifyToken,
			PhoneNumberID:     settings.WhatsApp.PhoneNumberID,
			BusinessAccountID: settings.WhatsApp.BusinessAccountID,
			OwnerUserID:       settings.Owner.WhatsAppUserID,
			GroupIDs:          whatsAppGroups(registry),
			Messages:          channelMessages,
			Taken:             repository.NewIntakeRequest(db),
			Intake:            intake,
			Notices:           router,
			Joins:             waClient,
			Now:               timeNow,
		})
		webhookCtx, stopWebhook := context.WithCancel(ctx)
		webhookDone := make(chan error, 1)
		go func() { webhookDone <- controllerwhatsapp.Serve(webhookCtx, settings.WhatsApp.Listen, webhook) }()
		defer func() {
			stopWebhook()
			if err := <-webhookDone; err != nil {
				log.Error().Err(err).Msg("the WhatsApp webhook stopped with an error")
			}
			webhook.Wait()
		}()
		log.Info().Msgf("serving the WhatsApp webhook on %s%s for %d group(s)", settings.WhatsApp.Listen, controllerwhatsapp.Path, len(whatsAppGroups(registry)))
	}
	stallWatch := usecase.NewStallWatch(usecase.StallWatchData{
		Runs:           repository.NewRun(db),
		Steps:          steps,
		Refusals:       steps,
		Waker:          starter,
		Asks:           repository.NewAsk(db),
		Inbox:          runInbox,
		Control:        controlQueue,
		Processes:      proc.New(),
		RepairStopped:  resourceWatch.RepairStopped,
		Progress:       nativeActivity().RunProgress,
		Waiting: func(run domain.Run) (bool, error) {
			product, ok := served[run.ChannelID]
			if !ok {
				return false, fmt.Errorf("channel %s is not served", run.ChannelID)
			}
			for _, repo := range product.Repos {
				review, err := reviews.State(run.IssueKey, repo.Name)
				if errors.Is(err, domain.ErrNotFound) {
					continue
				}
				if err != nil {
					return false, fmt.Errorf("cannot check owner review wait: %w", err)
				}
				if review.Decision == "starting" || review.Decision == "open" {
					return true, nil
				}
			}
			return false, nil
		},
		Blockers:       linearClient.BlockersOf,
		HostWaits:      hostWaits,
		Tick:           stallTick,
		Quiet:          stallQuiet,
		Recovery:       5 * time.Minute,
		MaxNudges:      2,
		Now:            timeNow,
		Sleep:          sleepContext,
	})
	relation.OnBlock(func(key domain.IssueKey) { stallWatch.InvalidateBlockers(key) })
	stallCtx, stopStall := context.WithCancel(ctx)
	stallDone := make(chan error, 1)
	go func() { stallDone <- stallWatch.Run(stallCtx) }()
	defer func() {
		stopStall()
		if err := <-stallDone; err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Msg("the stall watch stopped with an error")
		}
	}()
	go intake.RunReminders(ctx, remindTick)
	// the open requests live in memory: a restart hands the undecided ones to the control room again
	go func() {
		if err := intake.RecoverRequests(ctx); err != nil {
			log.Error().Err(err).Msg("cannot hand the waiting messages to the control room again")
		}
	}()
	if telegramClient != nil {
		// Slack stays the main channel: a Telegram fault only logs and retries, and never ends the serve
		telegramCtx, stopTelegram := context.WithCancel(ctx)
		telegramDone := make(chan struct{})
		go func() {
			defer close(telegramDone)
			bot, ok := telegramBot(telegramCtx, telegramClient, controllertelegram.DefaultBackoff)
			if !ok {
				return
			}
			telegramHandler := controllertelegram.NewHandler(ctx, controllertelegram.HandlerData{
				BotUserID:      bot.ID,
				AllowedUserIDs: settings.Telegram.AllowedUserIDs,
				Chats:          slices.Collect(maps.Keys(telegramChats)),
				Intake:         intake,
			})
			log.Info().Msgf("serving %d telegram chat(s)", len(telegramChats))
			if err := controllertelegram.Listen(telegramCtx, telegramClient, telegramHandler, controllertelegram.DefaultBackoff); err != nil {
				log.Error().Err(err).Msg("the telegram listener stopped with an error")
			}
			telegramHandler.Wait()
		}()
		defer func() {
			stopTelegram()
			<-telegramDone
		}()
	}
	socket := socketmode.New(api)
	log.Info().Msgf("serving %d channel(s)", len(channelIDs))
	err = controllerslack.Listen(ctx, socket, socket.Events, handler)
	handler.Wait()
	if errors.Is(context.Cause(ctx), errRestartRequested) {
		return errRestartRequested
	}
	return err
}

// telegramBot reads the bot's own user, trying again with a growing pause until it succeeds or ctx ends: the
// listener needs the bot's id to keep the quotes of the bot's own messages and no other bot's.
func telegramBot(ctx context.Context, client *telegram.Client, backoff controllertelegram.Backoff) (telegram.User, bool) {
	pause := backoff.First
	for {
		bot, err := client.Me(ctx)
		if err == nil {
			return bot, true
		}
		if ctx.Err() != nil {
			return telegram.User{}, false
		}
		log.Warn().Err(err).Msgf("cannot read the telegram bot: next try in %s", pause)
		select {
		case <-ctx.Done():
			return telegram.User{}, false
		case <-time.After(pause):
		}
		pause = min(2*pause, backoff.Max)
	}
}

// testCleanup removes the untagged images and the build cache that no image uses, so old test builds never fill the
// disk; a machine without docker skips it.
const testCleanup = "command -v docker >/dev/null 2>&1 || exit 0; docker image prune -f && docker builder prune -f"

// claudeProjects is the folder of the Claude Code transcripts of this user.
func claudeProjects() string {
	config := os.Getenv("CLAUDE_CONFIG_DIR")
	if config == "" {
		config = filepath.Join(os.Getenv("HOME"), ".claude")
	}
	return filepath.Join(config, "projects")
}

// antigravityBrain is the folder of the agy conversations of this user.
func antigravityBrain() string {
	return transcript.AntigravityBrain(os.Getenv("HOME"))
}

// nativeActivity reads the transcripts of every harness of this user.
func nativeActivity() transcript.Activity {
	return transcript.Activity{ClaudeProjects: claudeProjects(), AntigravityBrain: antigravityBrain()}
}

// startingIntake takes the test reply and request verbs from the start of the socket; the intake exists only after the start
// checks, so a verb sent before that is refused.
type startingIntake struct {
	intake atomic.Pointer[usecase.Intake]
}

var errIntakeStarting = errors.New("the service is still starting: try again in a minute")

var errRestartRequested = errors.New("restart requested")

// Unanswered is 0 before the intake exists: no message is taken yet.
func (s *startingIntake) Unanswered() int {
	intake := s.intake.Load()
	if intake == nil {
		return 0
	}
	return intake.Unanswered()
}

func (s *startingIntake) AnswerTestReply(ctx context.Context, id int64, answer string) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.AnswerTestReply(ctx, id, answer)
}

func (s *startingIntake) FileTestBug(ctx context.Context, id int64, d usecase.TestBugDecision) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.FileTestBug(ctx, id, d)
}

func (s *startingIntake) StartMainTest(ctx context.Context, c controllerslack.ReplaceMainTestClick) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.StartMainTest(ctx, c)
}

func (s *startingIntake) StartIssue(ctx context.Context, key domain.IssueKey) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.StartIssue(ctx, key)
}

func (s *startingIntake) NewIssue(ctx context.Context, project, title, body string) (linear.Issue, error) {
	intake := s.intake.Load()
	if intake == nil {
		return linear.Issue{}, errIntakeStarting
	}
	return intake.NewIssue(ctx, project, title, body)
}

func (s *startingIntake) DecideAnswer(ctx context.Context, id int64, answer string) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.DecideAnswer(ctx, id, answer)
}

func (s *startingIntake) DecideTest(ctx context.Context, id int64, repo string) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.DecideTest(ctx, id, repo)
}

func (s *startingIntake) RetryFailedTest(ctx context.Context, originalTS, repo string) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.RetryFailedTest(ctx, originalTS, repo)
}

func (s *startingIntake) DecideIssue(ctx context.Context, id int64, d usecase.IssueDecision) (domain.IntakeIssue, error) {
	intake := s.intake.Load()
	if intake == nil {
		return domain.IntakeIssue{}, errIntakeStarting
	}
	return intake.DecideIssue(ctx, id, d)
}

func (s *startingIntake) ReopenRequest(ctx context.Context, link string) error {
	intake := s.intake.Load()
	if intake == nil {
		return errIntakeStarting
	}
	return intake.ReopenRequest(ctx, link)
}

func (s *startingIntake) CorrectEndedBug(ctx context.Context, d usecase.BugCorrectionData) (usecase.BugCorrectionResult, error) {
	intake := s.intake.Load()
	if intake == nil { return usecase.BugCorrectionResult{}, errIntakeStarting }
	return intake.CorrectEndedBug(ctx, d)
}

func (s *startingIntake) RequestIssues(ctx context.Context, id int64, word string) ([]linear.IssueRef, error) {
	intake := s.intake.Load()
	if intake == nil {
		return nil, errIntakeStarting
	}
	return intake.RequestIssues(ctx, id, word)
}

func (s *startingIntake) IssueDetails(ctx context.Context, key domain.IssueKey) (linear.Issue, []linear.IssueRef, error) {
	intake := s.intake.Load()
	if intake == nil {
		return linear.Issue{}, nil, errIntakeStarting
	}
	return intake.IssueDetails(ctx, key)
}

const (
	// testReplyFolder, in the settings folder, keeps the files of the owner messages and test thread replies the control room reads.
	testReplyFolder   = "test-replies"
	startPollInterval = 5 * time.Second
	heartbeatTick     = time.Minute
	// waitTick is the pause between two checks of the issues that wait for their blockers.
	waitTick = time.Minute
	// testMarksFile keeps, in the settings folder, the threads that carry the reaction of an open test.
	testMarksFile = "test-marks.json"
	// testMarksTick is the pause between two checks of the open test.
	testMarksTick = 5 * time.Second
	// stallTick is the pause between two looks for run sessions that make no progress.
	stallTick = time.Minute
	stallQuiet = 10 * time.Minute
	// detachedRunCheck is the pause between two checks that the run of a detached red proof or gate has not ended.
	detachedRunCheck = 30 * time.Second
	// heardFile, in the settings folder, holds when the service last listened to Slack.
	heardFile = "slack-heard"
	// missedTick is the pause between two records of it.
	missedTick = 10 * time.Second
	// remindTick is the pause between two looks for messages that the control room left undecided.
	remindTick = time.Minute
	// controlQueueTick is the pause between two looks at the control room for the next queued line.
	controlQueueTick = 3 * time.Second
	// quotaTick is the pause between two checks for Antigravity sessions stopped on quota exhaustion.
	quotaTick = 30 * time.Second
	// resourceTick is one minute, the window of the load average that the resource watch reads.
	resourceTick = time.Minute
	// meterTick is how often the memory is read while a QA step or a test is measured alone.
	meterTick = 2 * time.Second
	ghTimeout         = time.Minute
	realizedAttempts  = 720 // one hour for a sleeping Mac
	dialogAttempts    = 12  // one minute after the session is realized
	testTimeout       = time.Hour
	testPollInterval  = 5 * time.Second
	testProbeTimeout  = 5 * time.Second
	restartAnswerGrace = time.Second
	// restartDrainLimit bounds the wait of a restart for the running red proofs and gates; the restart is called off after it.
	restartDrainLimit = 10 * time.Minute
	// testSlotFolder is under the home folder, so every service of the device shares the one test slot.
	testSlotFolder = ".local/state/autopilot"
)

// memAvailable reads MemAvailable of /proc/meminfo, in bytes. A system without /proc/meminfo, such as macOS, has
// no limit here.
func memAvailable() (uint64, error) {
	f, err := os.Open("/proc/meminfo")
	if errors.Is(err, os.ErrNotExist) {
		return math.MaxUint64, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cannot read /proc/meminfo: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "MemAvailable:" {
			continue
		}
		kib, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("cannot parse MemAvailable %q: %w", fields[1], err)
		}
		return kib << 10, nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("cannot read /proc/meminfo: %w", err)
	}
	return 0, errors.New("/proc/meminfo has no MemAvailable")
}

// scrubAgtermEnv removes every AGTERM_* variable, so the service never reports to the session that started it.
func scrubAgtermEnv() {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "AGTERM_") {
			os.Unsetenv(name)
		}
	}
}

// workspaceKey is the first label of the workspace URL, such as acme for https://acme.slack.com/.
func workspaceKey(workspaceURL string) string {
	u, err := url.Parse(workspaceURL)
	if err != nil {
		return ""
	}
	key, _, _ := strings.Cut(u.Hostname(), ".")
	return strings.ToLower(key)
}

// tunnelWait is how long a quick tunnel may take to print its public URL.
const tunnelWait = time.Minute

// tunnelRetry is the first wait after a quick tunnel does not open, as when several open at once and hit the rate
// limit of trycloudflare; it doubles up to tunnelMaxRetry.
const (
	tunnelRetry    = 30 * time.Second
	tunnelMaxRetry = 5 * time.Minute
)

// testPageTunnel names the test page among the tunnels.
const testPageTunnel = "test page"

// openTunnels gives the test page address and the public address of each test app. Without test_page.tunnel it is
// test_page.url and no app address. With it, it opens a cloudflared quick tunnel to the page and one to the app of
// each repo with a test, in the background and each again until it opens; they run until ctx ends. Until a tunnel
// opens, the cards show no Test button, or the app's own URL.
func openTunnels(ctx context.Context, settings config.Settings, registry config.Registry) (func() string, *tunnel.URLs) {
	urls := tunnel.NewURLs()
	if settings.TestPage.Tunnel != config.TunnelCloudflared {
		return func() string { return settings.TestPage.URL }, urls
	}
	pageURL := func() string {
		url, _ := urls.Get(testPageTunnel)
		return url
	}
	_, port, err := net.SplitHostPort(settings.TestPage.Listen)
	if err != nil {
		log.Error().Err(err).Msgf("cannot read the port of test_page.listen %q: the cards show no Test button", settings.TestPage.Listen)
	} else {
		urls.Keep(ctx, tunnel.Spec{Bin: "cloudflared", Name: testPageTunnel, Origin: "http://127.0.0.1:" + port,
			Wait: tunnelWait, Retry: tunnelRetry, MaxRetry: tunnelMaxRetry})
	}
	for _, project := range registry.Projects {
		for _, repo := range project.Repos {
			if !repo.Test.Enabled() {
				continue
			}
			probe, err := url.Parse(repo.Test.Probe())
			if err != nil {
				log.Error().Err(err).Msgf("cannot read the test URL of %s", repo.Name)
				continue
			}
			path := ""
			if browser, err := url.Parse(repo.Test.URL); err == nil {
				path = strings.TrimSuffix(browser.RequestURI(), "/")
			}
			urls.Keep(ctx, tunnel.Spec{Bin: "cloudflared", Name: repo.Name, Origin: probe.Scheme + "://" + probe.Host, Path: path,
				Wait: tunnelWait, Retry: tunnelRetry, MaxRetry: tunnelMaxRetry})
		}
	}
	return pageURL, urls
}

// withWhatsApp adds the WhatsApp group of each served project to the channels that intake takes messages from.
func withWhatsApp(served map[string]config.Project, enabled bool) map[string]config.Project {
	products := make(map[string]config.Project, len(served))
	for id, p := range served {
		products[id] = p
		if enabled && p.WhatsAppGroup != "" {
			products[string(domain.WhatsAppChannel(p.WhatsAppGroup))] = p
		}
	}
	return products
}

// whatsAppGroups are the WhatsApp group ids of the registry's projects.
func whatsAppGroups(registry config.Registry) []string {
	var groups []string
	for _, p := range registry.Projects {
		if p.WhatsAppGroup != "" {
			groups = append(groups, p.WhatsAppGroup)
		}
	}
	return groups
}

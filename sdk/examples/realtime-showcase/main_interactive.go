//go:build portaudio

// Package main is the realtime showcase in voice mode: talk to OpenAI
// Realtime or Gemini Live (-mode asm), or to a text model through VAD, STT and
// TTS (-mode vad), through your microphone and hear the replies, while the
// terminal prints every event the session produces — messages, barge-in with
// how much of the reply you heard, guardrail blocks, the picture tool, and
// what each call cost.
//
// Requirements: PortAudio (brew install portaudio), headphones (the open
// microphone would otherwise hear the reply and barge in on it), and
// OPENAI_API_KEY or GEMINI_API_KEY.
//
// Run with:
//
//	go run -tags portaudio . -provider openai
//	go run -tags portaudio . -provider gemini
//	go run -tags portaudio . -mode vad -provider openai
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
	"github.com/AltairaLabs/PromptKit/sdk/v2/examples/audiohelper"
)

func main() {
	setup, err := parseFlags()
	if err != nil {
		log.Fatal(err)
	}
	if err := runVoice(setup); err != nil {
		log.Fatal(err)
	}
}

// runVoice opens the voice session and runs it until Ctrl+C.
func runVoice(setup *providerSetup) error {
	session, err := audiohelper.NewSession(
		audiohelper.WithCaptureRate(setup.captureRate()),
		audiohelper.WithPlaybackRate(outputSampleRate),
	)
	if err != nil {
		return fmt.Errorf("open the microphone and speaker: %w", err)
	}
	defer session.Close()

	bus := events.NewEventBus()
	store := statestore.NewMemoryStore()
	elog := newEventLog(os.Stdout, store, conversationID)
	elog.speechCosts = setup.mode == modeVAD
	elog.attach(bus)

	// OpenVoice with an audio session paces the reply audio to the speaker
	// and, in ASM mode, tracks how much of each reply was heard.
	opts := append(logOptions(bus, store),
		setup.judgeProvider(),
		sdk.WithAudioSession(session),
		sdk.WithVoiceObserver(elog.observe),
	)
	modeOpts, _ := setup.sessionOptions()
	opts = append(opts, modeOpts...)
	opts = append(opts, setup.backchannelOptions()...)
	conv, err := sdk.OpenVoice(packPath, promptName, opts...)
	if err != nil {
		return fmt.Errorf("open the voice session: %w", err)
	}
	if err := registerTools(conv); err != nil {
		_ = conv.Close()
		return err
	}

	fmt.Println(setup.banner())
	fmt.Println("Listening. Use headphones. Try: \"tell me a long story\" (then talk over it),")
	fmt.Println("\"say the word pineapple\", \"tell me about Bruno\", then \"sure, tell me a story about him\",")
	fmt.Println("\"who is the uncle nobody mentions in Encanto?\", \"show me the picture\". Ctrl+C to quit.")
	fmt.Println()

	runErr := runUntilSignal(conv)
	closeErr := conv.Close()
	bus.Close()
	elog.end()
	if runErr != nil {
		return runErr
	}
	return closeErr
}

// runUntilSignal runs the session (microphone -> model -> speaker) until
// Ctrl+C or the session ends.
func runUntilSignal(conv *sdk.Conversation) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	errCh := make(chan error, 1)
	go func() { errCh <- conv.Start(ctx) }()
	select {
	case <-sig:
		fmt.Println()
		cancel()
		<-errCh
		return nil
	case err := <-errCh:
		return err
	}
}

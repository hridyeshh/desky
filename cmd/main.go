package main

import (
	"log"
	"net/http"
	"os"

	"github.com/joho/godotenv"

	"desky/internal/db"
	"desky/internal/handlers"
)

func main() {
	// Load .env for local dev; ignore error if the file is absent (e.g. on Railway).
	_ = godotenv.Load()

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		log.Fatal("DATABASE_URL is required")
	}

	database, err := db.Connect(databaseURL)
	if err != nil {
		log.Fatalf("database connect: %v", err)
	}
	defer database.Close()

	if err := database.Migrate(); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	h := handlers.New(database)

	// "Hey Desky" voice assistant: reap 'answered' state back to 'idle' ~25s
	// after the answer so the screen widget auto-clears.
	go h.VoiceIdleLoop()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.Health)
	mux.HandleFunc("GET /config", h.GetConfig)
	mux.HandleFunc("PUT /config", h.UpdateConfig)
	mux.HandleFunc("GET /events", h.Events)
	mux.HandleFunc("GET /widget/clock", h.Clock)
	mux.HandleFunc("GET /widget/weather", h.Weather)
	mux.HandleFunc("GET /widget/spotify", h.Spotify)
	mux.HandleFunc("GET /widget/quote", h.Quote)
	mux.HandleFunc("POST /widget/quote/shuffle", h.ShuffleQuote)
	mux.HandleFunc("GET /widget/pet", h.Pet)
	mux.HandleFunc("POST /widget/pet/feed", h.FeedPet)

	// Power standby
	mux.HandleFunc("POST /api/power", h.SetPower)

	// Countdown timer
	mux.HandleFunc("POST /api/timer", h.SetTimer)

	// Desk lamp. The bulb answers UDP on the Pi's LAN and Railway is not on it,
	// so this validates the command and hands it to the Pi over the SSE hub.
	mux.HandleFunc("POST /api/light", h.SetLight)

	// Alarms and reminders. The Pi fires these from its own clock against the
	// list pushed to it over SSE, so nothing here runs on a schedule — /fired is
	// the Pi reporting after the fact, and /dismiss and /snooze are the phone or
	// the desk encoder reaching back the other way.
	mux.HandleFunc("GET /scheduled", h.ListScheduled)
	mux.HandleFunc("POST /scheduled", h.CreateScheduled)
	mux.HandleFunc("PUT /scheduled/{id}", h.UpdateScheduled)
	mux.HandleFunc("DELETE /scheduled/{id}", h.DeleteScheduled)
	mux.HandleFunc("POST /scheduled/{id}/fired", h.ScheduledFired)
	mux.HandleFunc("POST /scheduled/{id}/dismiss", h.DismissScheduled)
	mux.HandleFunc("POST /scheduled/{id}/snooze", h.SnoozeScheduled)

	// Heartbeat / connectivity
	mux.HandleFunc("POST /api/heartbeat", h.Heartbeat)
	mux.HandleFunc("GET /api/status", h.Status)

	// GIF upload (Cloudinary)
	mux.HandleFunc("POST /api/upload-gif", h.UploadGIF)

	// "Hey Desky" voice assistant
	mux.HandleFunc("POST /voice/listening", h.Listening)
	// The phone asking the desk to listen, as though the wake word had fired.
	// Separate from /voice/listening, which is the Pi reporting it already has.
	mux.HandleFunc("POST /voice/trigger", h.Trigger)
	mux.HandleFunc("POST /voice/ask", h.Ask)
	mux.HandleFunc("POST /voice/audio", h.Audio)
	mux.HandleFunc("POST /voice/speech", h.Speech)
	// The Pi reports failures the server cannot see for itself — chiefly a bulb
	// that never answered the UDP command it was sent.
	mux.HandleFunc("POST /voice/error", h.VoiceError)
	mux.HandleFunc("GET /voice/latest", h.Latest)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	log.Printf("listening on :%s", port)
	if err := http.ListenAndServe(":"+port, handlers.CORS(handlers.Logging(mux))); err != nil {
		log.Fatalf("server: %v", err)
	}
}

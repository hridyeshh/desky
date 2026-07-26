package db

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	_ "github.com/lib/pq"
)

// Config holds the three screen widget slots for the single desk display,
// the global power state, and optional per-screen GIF URLs.
type Config struct {
	Screen1    string `json:"screen1"`
	Screen2    string `json:"screen2"`
	Screen3    string `json:"screen3"`
	PowerState string `json:"power_state"`
	GifURL1    string `json:"gif_url_1"`
	GifURL2    string `json:"gif_url_2"`
	GifURL3    string `json:"gif_url_3"`
	// Per-screen countdown timers. TimerEndN is the absolute Unix time (seconds)
	// at which the timer hits zero; 0 means no active timer. PrevN is the widget
	// to revert to after the "TIME'S UP" flash ends.
	TimerEnd1  int64  `json:"timer_end_1"`
	TimerEnd2  int64  `json:"timer_end_2"`
	TimerEnd3  int64  `json:"timer_end_3"`
	Prev1      string `json:"prev_1"`
	Prev2      string `json:"prev_2"`
	Prev3      string `json:"prev_3"`
	Brightness int    `json:"brightness"`
}

// DB wraps the sql.DB connection.
type DB struct {
	conn *sql.DB
}

// Connect opens a Postgres connection using the given DATABASE_URL.
func Connect(databaseURL string) (*DB, error) {
	conn, err := sql.Open("postgres", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &DB{conn: conn}, nil
}

// Close closes the underlying connection.
func (d *DB) Close() error {
	return d.conn.Close()
}

// Migrate creates the config table if it does not exist and seeds a default
// config row on first run. There is only ever one config row (id = 1).
func (d *DB) Migrate() error {
	_, err := d.conn.Exec(`
		CREATE TABLE IF NOT EXISTS config (
			id      INTEGER PRIMARY KEY DEFAULT 1,
			screen1 TEXT NOT NULL,
			screen2 TEXT NOT NULL,
			screen3 TEXT NOT NULL,
			CONSTRAINT single_row CHECK (id = 1)
		)
	`)
	if err != nil {
		return fmt.Errorf("create config table: %w", err)
	}

	// Additive migrations for power state and per-screen GIF URLs.
	for _, stmt := range []string{
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS power_state TEXT NOT NULL DEFAULT 'ON'`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS gif_url_1 TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS gif_url_2 TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS gif_url_3 TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS timer_end_1 BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS timer_end_2 BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS timer_end_3 BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS prev_1 TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS prev_2 TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS prev_3 TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS brightness INTEGER NOT NULL DEFAULT 100`,
	} {
		if _, err := d.conn.Exec(stmt); err != nil {
			return fmt.Errorf("migrate config columns: %w", err)
		}
	}

	// Seed default config only if the table is empty.
	var count int
	if err := d.conn.QueryRow(`SELECT COUNT(*) FROM config`).Scan(&count); err != nil {
		return fmt.Errorf("count config rows: %w", err)
	}
	if count == 0 {
		_, err := d.conn.Exec(
			`INSERT INTO config (id, screen1, screen2, screen3) VALUES (1, $1, $2, $3)`,
			"clock", "gif", "music",
		)
		if err != nil {
			return fmt.Errorf("seed default config: %w", err)
		}
		log.Println("seeded default config: clock / gif / music")
	}

	// Digital pet: single-row table tracking feeding + happiness baseline.
	if _, err := d.conn.Exec(`
		CREATE TABLE IF NOT EXISTS pet (
			id               INTEGER PRIMARY KEY DEFAULT 1,
			happiness        INTEGER DEFAULT 80,
			last_fed         TIMESTAMPTZ DEFAULT NOW(),
			last_interaction TIMESTAMPTZ DEFAULT NOW(),
			name             TEXT DEFAULT 'Pixel',
			CONSTRAINT pet_single_row CHECK (id = 1)
		)
	`); err != nil {
		return fmt.Errorf("create pet table: %w", err)
	}
	if _, err := d.conn.Exec(`INSERT INTO pet (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
		return fmt.Errorf("seed pet: %w", err)
	}

	// "Hey Desky" voice assistant: single-row conversation state, upserted.
	// state is one of 'idle', 'listening', 'thinking', 'speaking', 'answered',
	// 'error'. The column is plain TEXT with no CHECK constraint, so widening
	// the set of states needs no migration.
	if _, err := d.conn.Exec(`
		CREATE TABLE IF NOT EXISTS voice_conversation (
			id         INTEGER PRIMARY KEY DEFAULT 1,
			question   TEXT DEFAULT '',
			answer     TEXT DEFAULT '',
			state      TEXT DEFAULT 'idle',
			updated_at TIMESTAMPTZ DEFAULT NOW(),
			CONSTRAINT voice_single_row CHECK (id = 1)
		)
	`); err != nil {
		return fmt.Errorf("create voice_conversation table: %w", err)
	}
	if _, err := d.conn.Exec(`INSERT INTO voice_conversation (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
		return fmt.Errorf("seed voice_conversation: %w", err)
	}

	return nil
}

// VoiceConversation is the single-row "Hey Desky" state.
type VoiceConversation struct {
	Question  string    `json:"question"`
	Answer    string    `json:"answer"`
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GetVoice returns the current voice conversation row.
func (d *DB) GetVoice() (VoiceConversation, error) {
	var v VoiceConversation
	err := d.conn.QueryRow(
		`SELECT question, answer, state, updated_at FROM voice_conversation WHERE id = 1`,
	).Scan(&v.Question, &v.Answer, &v.State, &v.UpdatedAt)
	if err != nil {
		return v, fmt.Errorf("get voice: %w", err)
	}
	return v, nil
}

// SetVoiceListening flips state to 'listening' the instant the Pi hears the
// wake word, clearing the previous exchange so the screen shows a fresh prompt.
func (d *DB) SetVoiceListening() (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET question = '', answer = '', state = 'listening', updated_at = NOW() WHERE id = 1`,
	); err != nil {
		return VoiceConversation{}, fmt.Errorf("set voice listening: %w", err)
	}
	return d.GetVoice()
}

// SetVoiceError flips state to 'error' after a failed exchange, keeping the
// question so the screen can show what was misheard. The reaper clears it.
func (d *DB) SetVoiceError() (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET answer = '', state = 'error', updated_at = NOW() WHERE id = 1`,
	); err != nil {
		return VoiceConversation{}, fmt.Errorf("set voice error: %w", err)
	}
	return d.GetVoice()
}

// SetVoiceThinking records a new question and flips state to 'thinking',
// clearing any previous answer.
func (d *DB) SetVoiceThinking(question string) (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET question = $1, answer = '', state = 'thinking', updated_at = NOW() WHERE id = 1`,
		question,
	); err != nil {
		return VoiceConversation{}, fmt.Errorf("set voice thinking: %w", err)
	}
	return d.GetVoice()
}

// SetVoiceAnswered stores Claude's answer and flips state to 'answered'.
func (d *DB) SetVoiceAnswered(answer string) (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET answer = $1, state = 'answered', updated_at = NOW() WHERE id = 1`,
		answer,
	); err != nil {
		return VoiceConversation{}, fmt.Errorf("set voice answered: %w", err)
	}
	return d.GetVoice()
}

// SetVoiceIdle resets state to 'idle' and clears the answer. Used on Claude
// failure so state is never left stuck on 'thinking'.
func (d *DB) SetVoiceIdle() (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET answer = '', state = 'idle', updated_at = NOW() WHERE id = 1`,
	); err != nil {
		return VoiceConversation{}, fmt.Errorf("set voice idle: %w", err)
	}
	return d.GetVoice()
}

// ExpireStaleVoice flips state back to 'idle' once the current state has been
// held longer than its timeout, keeping the question/answer text as history.
// Each state clears on its own clock: an answer lingers so it can be read, an
// error clears fast so the screen returns to its normal widget, and 'listening'
// has a backstop so a false wake-word trigger can't pin the screen forever.
// Returns the row and whether it changed. Used by the auto-idle reaper.
func (d *DB) ExpireStaleVoice(answeredSecs, errorSecs, listeningSecs int) (VoiceConversation, bool, error) {
	res, err := d.conn.Exec(
		`UPDATE voice_conversation SET state = 'idle', updated_at = NOW()
		 WHERE id = 1 AND (
		     (state = 'answered'  AND updated_at < NOW() - make_interval(secs => $1)) OR
		     (state = 'error'     AND updated_at < NOW() - make_interval(secs => $2)) OR
		     (state = 'listening' AND updated_at < NOW() - make_interval(secs => $3))
		 )`,
		answeredSecs, errorSecs, listeningSecs,
	)
	if err != nil {
		return VoiceConversation{}, false, fmt.Errorf("expire voice: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return VoiceConversation{}, false, nil
	}
	v, err := d.GetVoice()
	return v, true, err
}

// Pet is the digital-pet row. Happiness is the baseline recorded at LastFed;
// the current displayed happiness is that baseline minus time-based decay,
// computed in the handler.
type Pet struct {
	Name      string    `json:"name"`
	Happiness int       `json:"happiness"`
	LastFed   time.Time `json:"last_fed"`
}

// GetPet returns the single pet row.
func (d *DB) GetPet() (Pet, error) {
	var p Pet
	err := d.conn.QueryRow(`SELECT name, happiness, last_fed FROM pet WHERE id = 1`).
		Scan(&p.Name, &p.Happiness, &p.LastFed)
	if err != nil {
		return p, fmt.Errorf("get pet: %w", err)
	}
	return p, nil
}

// FeedPet sets the happiness baseline and resets the feed/interaction clocks.
func (d *DB) FeedPet(happiness int) (Pet, error) {
	if _, err := d.conn.Exec(
		`UPDATE pet SET happiness = $1, last_fed = NOW(), last_interaction = NOW() WHERE id = 1`,
		happiness,
	); err != nil {
		return Pet{}, fmt.Errorf("feed pet: %w", err)
	}
	return d.GetPet()
}

// GetConfig returns the single config row.
func (d *DB) GetConfig() (Config, error) {
	var c Config
	err := d.conn.QueryRow(
		`SELECT screen1, screen2, screen3, power_state, gif_url_1, gif_url_2, gif_url_3,
		        timer_end_1, timer_end_2, timer_end_3, prev_1, prev_2, prev_3, brightness
		 FROM config WHERE id = 1`,
	).Scan(&c.Screen1, &c.Screen2, &c.Screen3, &c.PowerState, &c.GifURL1, &c.GifURL2, &c.GifURL3,
		&c.TimerEnd1, &c.TimerEnd2, &c.TimerEnd3, &c.Prev1, &c.Prev2, &c.Prev3, &c.Brightness)
	if err != nil {
		return c, fmt.Errorf("get config: %w", err)
	}
	return c, nil
}

// UpdateConfig applies partial updates. Any non-nil field is written; nil
// fields are left unchanged. Returns the updated full config.
func (d *DB) UpdateConfig(screen1, screen2, screen3, gifURL1, gifURL2, gifURL3 *string, brightness *int) (Config, error) {
	_, err := d.conn.Exec(`
		UPDATE config SET
			screen1    = COALESCE($1, screen1),
			screen2    = COALESCE($2, screen2),
			screen3    = COALESCE($3, screen3),
			gif_url_1  = COALESCE($4, gif_url_1),
			gif_url_2  = COALESCE($5, gif_url_2),
			gif_url_3  = COALESCE($6, gif_url_3),
			brightness = COALESCE($7, brightness)
		WHERE id = 1
	`, screen1, screen2, screen3, gifURL1, gifURL2, gifURL3, brightness)
	if err != nil {
		return Config{}, fmt.Errorf("update config: %w", err)
	}
	return d.GetConfig()
}

// SetPowerState writes the global power state ("ON" or "OFF").
func (d *DB) SetPowerState(state string) (Config, error) {
	_, err := d.conn.Exec(
		`UPDATE config SET power_state = $1 WHERE id = 1`, state,
	)
	if err != nil {
		return Config{}, fmt.Errorf("set power state: %w", err)
	}
	return d.GetConfig()
}

// SetTimer starts a countdown on the given screen (1–3): sets the slot to
// "timer", records the absolute end time, and snapshots the widget to revert
// to when the timer finishes. If the screen already shows a timer, the stored
// prev is preserved so repeated timers don't lose the original widget.
func (d *DB) SetTimer(screen int, endUnix int64, prev string) (Config, error) {
	var screenCol, endCol, prevCol string
	switch screen {
	case 1:
		screenCol, endCol, prevCol = "screen1", "timer_end_1", "prev_1"
	case 2:
		screenCol, endCol, prevCol = "screen2", "timer_end_2", "prev_2"
	case 3:
		screenCol, endCol, prevCol = "screen3", "timer_end_3", "prev_3"
	default:
		return Config{}, fmt.Errorf("invalid screen %d", screen)
	}

	// Only overwrite prev when the slot is not already a timer, so re-arming a
	// timer keeps the original underlying widget.
	query := fmt.Sprintf(`
		UPDATE config SET
			%[3]s = CASE WHEN %[1]s = 'timer' THEN %[3]s ELSE $1 END,
			%[1]s = 'timer',
			%[2]s = $2
		WHERE id = 1
	`, screenCol, endCol, prevCol)

	if _, err := d.conn.Exec(query, prev, endUnix); err != nil {
		return Config{}, fmt.Errorf("set timer: %w", err)
	}
	return d.GetConfig()
}

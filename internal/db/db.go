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
	// NightMode is the rule the phone edits: "auto", "on" or "off". NightActive
	// is what that rule resolves to right now, and it is derived on every read
	// rather than stored — a stored flag would need something to wake up at
	// 22:00 and flip it, and nothing here runs on a schedule.
	//
	// Both are sent because they answer different questions: the app renders the
	// rule in its picker, and the Pi only ever wants the verdict.
	NightMode   string `json:"night_mode"`
	NightActive bool   `json:"night_active"`
}

// The warm window: 22:00 until 07:00 the next morning.
const (
	nightStartHour = 22
	nightEndHour   = 7
)

// istLocation is Asia/Kolkata, the display's timezone, with the same fixed
// +5:30 fallback handlers.istLocation uses for the clock widget. Duplicated
// rather than shared because handlers already imports this package.
var istLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Kolkata"); err == nil {
		return loc
	}
	return time.FixedZone("IST", 5*60*60+30*60)
}()

// nightActive resolves a night_mode rule against a wall clock.
//
// The window wraps midnight, so the test is an OR of two half-open ranges
// rather than the single range a same-day window would use: 22:00-23:59 belongs
// to the evening that opened it and 00:00-06:59 to the morning that closes it.
// Writing it as start <= h && h < end would make the window empty.
func nightActive(mode string, now time.Time) bool {
	switch mode {
	case "on":
		return true
	case "off":
		return false
	}
	h := now.In(istLocation).Hour()
	return h >= nightStartHour || h < nightEndHour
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
		`ALTER TABLE config ADD COLUMN IF NOT EXISTS night_mode TEXT NOT NULL DEFAULT 'auto'`,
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

	// Things that happen later: alarms and reminders. The first multi-row table
	// here — every other one holds a single row because it describes one device,
	// but there is no reason to own only one alarm.
	//
	// One table with a kind rather than two, because the two share everything
	// that is hard: when to fire, how the Pi hears about it, and what stops it
	// firing twice. They differ only in what happens at the moment they go off,
	// and that is a branch on the Pi, not a schema.
	//
	// hour/minute/days is the rule the phone edits; next_at is the instant it
	// resolves to. Both are stored because different readers ask for different
	// ones: the app renders the rule, and the Pi — which fires from its own clock
	// so that a dead network at 07:00 costs nothing — is pushed the instant.
	// Keeping next_at here rather than deriving it per request is also what keeps
	// weekday arithmetic in Go alone, instead of a second copy in Python that
	// could disagree.
	//
	// A reminder is a row with days = 0 and kind = 'reminder': one-shot was
	// already expressible, so it needed no column of its own. label carries the
	// text either way — an alarm's name and a reminder's message are the same
	// field doing the same job, drawn on the panel and read aloud.
	if _, err := d.conn.Exec(`
		CREATE TABLE IF NOT EXISTS scheduled_items (
			id           SERIAL PRIMARY KEY,
			kind         TEXT NOT NULL DEFAULT 'alarm',
			hour         SMALLINT NOT NULL,
			minute       SMALLINT NOT NULL,
			days         SMALLINT NOT NULL DEFAULT 0,
			label        TEXT NOT NULL DEFAULT '',
			enabled      BOOLEAN NOT NULL DEFAULT TRUE,
			next_at      TIMESTAMPTZ NOT NULL,
			fired_at     TIMESTAMPTZ,
			dismissed_at TIMESTAMPTZ,
			created_at   TIMESTAMPTZ DEFAULT NOW()
		)
	`); err != nil {
		return fmt.Errorf("create scheduled_items table: %w", err)
	}

	return nil
}

// ScheduledItem is one thing that happens later: an alarm or a reminder.
//
// Kind is 'alarm' or 'reminder'. It changes nothing about how the row is stored
// or when it fires — only what the Pi does at the moment it does.
//
// Days is a 7-bit weekday mask, bit 0 = Sunday, matching time.Weekday() so no
// mapping layer is needed anywhere. 0 means it fires once and then disables
// itself, which is every reminder and a one-off alarm.
//
// Label is the text: an alarm's name and a reminder's message. Both are drawn
// on the panel and read aloud, so they are one field.
//
// NextAt is Unix seconds rather than a time.Time because its consumer over the
// wire is the Pi, which compares it against its own clock. Ringing is derived in
// SQL, not stored: an alarm is ringing when it has fired, has not been
// dismissed, and has not yet run past the cap. A reminder is never ringing —
// nothing about it waits to be answered.
type ScheduledItem struct {
	ID      int    `json:"id"`
	Kind    string `json:"kind"`
	Hour    int    `json:"hour"`
	Minute  int    `json:"minute"`
	Days    int    `json:"days"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
	NextAt  int64  `json:"next_at"`
	Ringing bool   `json:"ringing"`
}

// scheduledColumns is the shared SELECT list. capSecs bounds how long a fired
// alarm still counts as ringing, so a Pi that vanished mid-ring cannot leave a
// row claiming to ring forever.
//
// The kind test in the ringing expression is what keeps a reminder out of that
// state structurally rather than by convention: a reminder sets fired_at like
// anything else, and without the test it would read as ringing for ten minutes
// afterwards and put the phone into an overlay nothing can dismiss.
const scheduledColumns = `
	id, kind, hour, minute, days, label, enabled,
	EXTRACT(EPOCH FROM next_at)::BIGINT,
	(kind = 'alarm' AND fired_at IS NOT NULL AND dismissed_at IS NULL
	 AND fired_at > NOW() - make_interval(secs => $1)) `

func scanItems(rows *sql.Rows) ([]ScheduledItem, error) {
	defer rows.Close()
	// Non-nil empty slice: this marshals to [] rather than null, and the Pi's
	// CONFIG.update() would otherwise land a None where a list is expected.
	out := []ScheduledItem{}
	for rows.Next() {
		var s ScheduledItem
		if err := rows.Scan(&s.ID, &s.Kind, &s.Hour, &s.Minute, &s.Days, &s.Label,
			&s.Enabled, &s.NextAt, &s.Ringing); err != nil {
			return nil, fmt.Errorf("scan scheduled item: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListScheduled returns every alarm and reminder, soonest first.
func (d *DB) ListScheduled(capSecs int) ([]ScheduledItem, error) {
	rows, err := d.conn.Query(`SELECT`+scheduledColumns+`FROM scheduled_items ORDER BY next_at`, capSecs)
	if err != nil {
		return nil, fmt.Errorf("list scheduled: %w", err)
	}
	return scanItems(rows)
}

// GetItem returns one scheduled item by id.
func (d *DB) GetItem(id, capSecs int) (ScheduledItem, error) {
	rows, err := d.conn.Query(`SELECT`+scheduledColumns+`FROM scheduled_items WHERE id = $2`, capSecs, id)
	if err != nil {
		return ScheduledItem{}, fmt.Errorf("get scheduled item: %w", err)
	}
	list, err := scanItems(rows)
	if err != nil {
		return ScheduledItem{}, err
	}
	if len(list) == 0 {
		return ScheduledItem{}, sql.ErrNoRows
	}
	return list[0], nil
}

// CreateItem inserts an alarm or reminder. nextAt is computed by the caller,
// which is the side that knows the display's timezone.
func (d *DB) CreateItem(kind string, hour, minute, days int, label string, nextAt time.Time) (int, error) {
	var id int
	err := d.conn.QueryRow(
		`INSERT INTO scheduled_items (kind, hour, minute, days, label, next_at)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		kind, hour, minute, days, label, nextAt,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create scheduled item: %w", err)
	}
	return id, nil
}

// UpdateItem applies partial updates; nil fields are left alone. Any edit
// re-arms the item — fired_at and dismissed_at are cleared, so an edited alarm
// never keeps the ringing state of its previous self.
func (d *DB) UpdateItem(id int, hour, minute, days *int, label *string, enabled *bool, nextAt time.Time) error {
	res, err := d.conn.Exec(`
		UPDATE scheduled_items SET
			hour         = COALESCE($2, hour),
			minute       = COALESCE($3, minute),
			days         = COALESCE($4, days),
			label        = COALESCE($5, label),
			enabled      = COALESCE($6, enabled),
			next_at      = $7,
			fired_at     = NULL,
			dismissed_at = NULL
		WHERE id = $1
	`, id, hour, minute, days, label, enabled, nextAt)
	if err != nil {
		return fmt.Errorf("update scheduled item: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteItem removes an alarm or reminder.
func (d *DB) DeleteItem(id int) error {
	res, err := d.conn.Exec(`DELETE FROM scheduled_items WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete scheduled item: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MarkFired records that the Pi fired this item and advances it: a one-off
// alarm or a reminder disables itself, a recurring alarm re-arms at the next
// matching weekday, which the caller has already computed.
//
// The fired_at guard makes this idempotent. The Pi fires from its own clock and
// retries this POST, so the same item can arrive twice; without the guard the
// second call would advance an already-advanced alarm by another whole week.
// Reports whether this call was the one that took it.
func (d *DB) MarkFired(id int, nextAt time.Time, recurring bool) (bool, error) {
	res, err := d.conn.Exec(`
		UPDATE scheduled_items SET
			fired_at     = NOW(),
			dismissed_at = NULL,
			enabled      = CASE WHEN $3 THEN enabled ELSE FALSE END,
			next_at      = $2
		WHERE id = $1 AND fired_at IS NULL
	`, id, nextAt, recurring)
	if err != nil {
		return false, fmt.Errorf("mark scheduled item fired: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DismissItem stops a ringing alarm. Safe on one that is not ringing, and on a
// reminder, which never rings and so has nothing to stop.
func (d *DB) DismissItem(id int) error {
	res, err := d.conn.Exec(`UPDATE scheduled_items SET dismissed_at = NOW() WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("dismiss scheduled item: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SnoozeItem stops the current ring and re-arms at nextAt. Clearing fired_at is
// what lets it ring again: MarkFired only takes a row whose fired_at is NULL.
func (d *DB) SnoozeItem(id int, nextAt time.Time) error {
	res, err := d.conn.Exec(`
		UPDATE scheduled_items SET next_at = $2, fired_at = NULL, dismissed_at = NULL, enabled = TRUE
		WHERE id = $1
	`, id, nextAt)
	if err != nil {
		return fmt.Errorf("snooze scheduled item: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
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

// SetVoiceAnswered stores the model's answer and flips state to 'answered'. The
// question comes along because 'thinking' may have been set without it.
func (d *DB) SetVoiceAnswered(question, answer string) (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET question = $1, answer = $2, state = 'answered', updated_at = NOW() WHERE id = 1`,
		question, answer,
	); err != nil {
		return VoiceConversation{}, fmt.Errorf("set voice answered: %w", err)
	}
	return d.GetVoice()
}

// SetVoiceIdle resets the row as though nothing had been said. Used when a
// recording turned out to hold no question, so state is never left stuck on
// 'listening' or 'thinking'. The question goes too: by then it can be a line of
// somebody else's conversation, and /voice/latest would keep serving it.
func (d *DB) SetVoiceIdle() (VoiceConversation, error) {
	if _, err := d.conn.Exec(
		`UPDATE voice_conversation SET question = '', answer = '', state = 'idle', updated_at = NOW() WHERE id = 1`,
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
		        timer_end_1, timer_end_2, timer_end_3, prev_1, prev_2, prev_3, brightness,
		        night_mode
		 FROM config WHERE id = 1`,
	).Scan(&c.Screen1, &c.Screen2, &c.Screen3, &c.PowerState, &c.GifURL1, &c.GifURL2, &c.GifURL3,
		&c.TimerEnd1, &c.TimerEnd2, &c.TimerEnd3, &c.Prev1, &c.Prev2, &c.Prev3, &c.Brightness,
		&c.NightMode)
	if err != nil {
		return c, fmt.Errorf("get config: %w", err)
	}
	// Every path that returns a Config ends here, so deriving it once at this
	// choke point is what keeps night_active from going missing on the SSE
	// broadcasts that carry a config to the Pi.
	c.NightActive = nightActive(c.NightMode, time.Now())
	return c, nil
}

// UpdateConfig applies partial updates. Any non-nil field is written; nil
// fields are left unchanged. Returns the updated full config.
func (d *DB) UpdateConfig(screen1, screen2, screen3, gifURL1, gifURL2, gifURL3 *string, brightness *int, nightMode *string) (Config, error) {
	_, err := d.conn.Exec(`
		UPDATE config SET
			screen1    = COALESCE($1, screen1),
			screen2    = COALESCE($2, screen2),
			screen3    = COALESCE($3, screen3),
			gif_url_1  = COALESCE($4, gif_url_1),
			gif_url_2  = COALESCE($5, gif_url_2),
			gif_url_3  = COALESCE($6, gif_url_3),
			brightness = COALESCE($7, brightness),
			night_mode = COALESCE($8, night_mode)
		WHERE id = 1
	`, screen1, screen2, screen3, gifURL1, gifURL2, gifURL3, brightness, nightMode)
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

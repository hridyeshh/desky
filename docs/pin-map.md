# Desky — Pin & Bus Audit

Standing reference for what is already claimed on the Pi Zero 2W, captured before
adding 2x GC9A01 displays, a PCA9685, MG90S servos, and a CSI camera.

> **Where the firmware actually lives.** None of the audited code is in this repo.
> This repo (`Projects/desky`) is the **Go backend** — `net/http` + Postgres on
> Railway, no GPIO of any kind. The Pi firmware (`main.py`, `encoder.py`,
> `widgets/`, `requirements.txt`, `setup.sh`) is a **separate git repo** at
> `~/Desktop/everything/display`, deployed to `/home/hridyesh/display` on the Pi.
> All `source file` paths below are relative to that repo.

## Pin map

| Component | Bus | CS/CE line | GPIO pins used (BCM) | Source file |
|---|---|---|---|---|
| Screen 1 — ILI9341 240x320 | SPI0 (`/dev/spidev0.0`) | CE0 = **GPIO8** | DC **24**, RST **25**; bus MOSI 10, MISO 9, SCLK 11 | `main.py:833` |
| Screen 2 — ILI9341 240x320 | SPI0 (`/dev/spidev0.1`) | CE1 = **GPIO7** | DC **24** *(shared with screen 1)*, RST **none** *(rides screen 1's GPIO25)*; bus 10/9/11 | `main.py:834` |
| Screen 3 — ILI9341 240x320 | SPI1 (`/dev/spidev1.0`) | CE0 = **GPIO18** | DC **22**, RST **23**; bus MOSI 20, MISO 19, SCLK 21 | `main.py:835` |
| Backlight brightness (PWM, all screens) | none (soft PWM via lgpio) | — | **GPIO17** @ 1 kHz `tx_pwm` | `main.py:24,352,829` |
| Backlight enable | none | — | *unset* — `BACKLIGHT_PIN = None`, `set_backlight()` returns immediately | `main.py:23,341` |
| Rotary encoder (**not deployed**) | none (GPIO alerts) | — | A **17**, B **27**, BTN **26** — all internal pull-up | `encoder.py:6-8,49-51` |
| Startup RST pulse | none | — | **25**, **23** driven low→high once before panel init | `main.py:820-825` |
| `eyes_test.py` bench harness (manual, not a service) | SPI0 (`/dev/spidev0.1`) | CE1 = **GPIO7** | DC **24**, RST **25** | `eyes_test.py:61` |
| Wake-word listener (`desky-voice`) | USB/ALSA mic only | — | **none** — no GPIO/SPI/I2C anywhere in `voice/` | `voice/wake_word.py` |
| All widget modules | — | — | **none** — pure Pillow rendering, zero hardware access | `widgets/*.py` |

## 1. Display driver library

**No `luma.lcd`, no Adafruit CircuitPython, no `RPi.GPIO`, no `gpiozero`.**

`requirements.txt` is: `numpy`, `Pillow`, `requests`, `spidev`, `lgpio`, `icalendar`,
`recurring-ical-events`.

The panels are driven by a hand-rolled `DisplayPanel` class (`main.py:157`) that
talks raw `spidev` (`SpiDev.open(port, device)`, `writebytes2`) and toggles DC/RST
with `lgpio`. The ILI9341 init sequence is written out by hand as literal command
bytes (`main.py:190-215`).

**What this means for your new hardware:** pins are declared as plain ints passed
to the `DisplayPanel` constructor — there is no library-level pin registry, no
`board.D24`, no device-tree-driven pin claim. Adding the GC9A01s means another
`DisplayPanel(...)` line with its own `dc`/`rst`, plus a GC9A01 init sequence
(the existing `_init()` is ILI9341-specific — different gamma/power registers,
though `0x2A/0x2B/0x2C` windowing and `0x3A` RGB565 carry over unchanged).

Note the CS line is **never** touched in Python: `spi.open(port, device)` hands
chip-select to the kernel SPI driver, so CE assignment is purely a function of
`device=` plus whatever `config.txt` enables.

## 2. I2C — GPIO2 / GPIO3 are FREE

**Definitive: yes, free.** A strict sweep of the entire firmware tree for
`import smbus` / `smbus2` / `import board` / `busio` / `adafruit_*` / `PCA9685` /
`/dev/i2c*` / `dtparam=i2c` returned **zero matches**.

The only case-insensitive hits in a looser grep were substring false positives —
`TUE`**`SDA`**`Y`, `` `scl` ``era, DI**`SCL`**AIMER — not bus references.

So GPIO2 (SDA1) and GPIO3 (SCL1) are unclaimed by any code in this project. The
PCA9685 can take them at its default address `0x40`, and it drives the MG90S
servos off its own PCA outputs — **zero additional Pi GPIO** for the servos.

The CSI camera uses the dedicated ribbon connector and costs no GPIO either.

## 3. `/boot/config.txt` and `dtoverlay` — NOT IN THIS REPO

**Zero references.** No file in the firmware repo mentions `/boot/config.txt`,
`/boot/firmware/config.txt`, `dtoverlay`, `dtparam`, or `raspi-config`.
`setup.sh` installs apt packages, builds the venv, and installs systemd units —
**it never enables SPI or I2C.**

> ⚠️ **The live `config.txt` exists only on the Pi's boot partition and cannot be
> audited from here.** Everything below about SPI1 and CE line assignment is
> inferred from the Pi's fixed alt-function mapping, not read from your actual
> config. **Paste the current `config.txt` if the CE assignments matter** — which
> they do, see the GPIO17 conflict below.

Two things are certainly in that file already, since the hardware works today:
`dtparam=spi=on` (or an `spi0-2cs` overlay) for SPI0, and **some `spi1-*cs`
overlay** — SPI1 is not enabled by default on any Pi, yet `main.py:835` opens
`/dev/spidev1.0`.

**Which `spi1-*cs` variant is enabled decides whether you have a pin conflict:**

| Overlay | CE lines claimed by kernel | Effect on GPIO17 |
|---|---|---|
| `dtoverlay=spi1-1cs` | CE0 = GPIO18 only | GPIO17 stays free ✅ |
| `dtoverlay=spi1-2cs` | CE0 = 18, **CE1 = 17** | collides with backlight PWM ❌ |
| `dtoverlay=spi1-3cs` | CE0 = 18, **CE1 = 17**, CE2 = 16 | collides with backlight PWM ❌ |

Since the backlight PWM currently works, `spi1-1cs` is the near-certain answer —
but confirm it before planning, because a spare SPI1 CE is exactly what you'd
reach for to hang a GC9A01 off.

## 4. Conflicts and notes

**GPIO17 is claimed twice in code.** `main.py:24` uses it as `BRIGHTNESS_PIN`
(1 kHz PWM backlight); `encoder.py:6` uses it as encoder channel A. This is
**latent, not live**: `encoder.py` has **no systemd unit** — `setup.sh` installs
only `desky` and `desky-watch`, and `deploy.sh` restarts only `desky` and
`desky-voice`. Nothing launches the encoder, and `test_scheduled.py:162` says as
much ("Until the desk encoder runs…"). The moment you deploy the encoder, its
`gpio_claim_alert(17)` and the backlight `tx_pwm(17)` fight. **Move the encoder
to a free pin before wiring it.** GPIO17 also becomes a three-way conflict if
`config.txt` turns out to use `spi1-2cs`/`-3cs`.

**GPIO24 (DC) is shared by screens 1 and 2 by design.** Both sit on SPI0 and
interleave DC on one line, serialised by `SPI_LOCK` (`main.py:26`). Any new SPI0
device must take that lock or it will corrupt both panels — `eyes_test.py:413`
documents exactly this failure. **A GC9A01 on SPI0 needs its own DC pin**, since
DC must be stable across a whole transfer.

**GPIO25 (RST) is shared.** Screen 2 is constructed with `rst=None` and relies on
screen 1's reset line, pulsed once at startup (`main.py:820-825`).

**Bus headroom is the real constraint.** SPI0 already carries two 240x320 panels
at 16 MHz; SPI1 carries one at 8 MHz. Each full frame is 240×320×2 = 150 KB.
Two more GC9A01s (240×240×2 = 115 KB/frame each) on an already-shared SPI0 will
cut everyone's frame rate — `eyes_test.py` exists to measure precisely this, so
benchmark before committing to a bus.

### Pin availability for the new hardware

| GPIO | Status |
|---|---|
| 2, 3 | **Free** — I2C SDA1/SCL1, take these for the PCA9685 |
| 4, 5, 6 | **Free** |
| 12, 13 | **Free** — hardware PWM channels, best spare choice if you want real PWM |
| 14, 15 | Free but UART TXD/RXD — check serial console is off first |
| 16 | Free *unless* `config.txt` uses `spi1-3cs` (would be SPI1 CE2) |
| 0, 1 | Reserved — HAT ID EEPROM, avoid |
| 7, 8, 9, 10, 11 | **Taken** — SPI0 CE1/CE0/MISO/MOSI/SCLK |
| 17 | **Taken** — backlight PWM (and encoder A, undeployed) |
| 18, 19, 20, 21 | **Taken** — SPI1 CE0/MISO/MOSI/SCLK |
| 22, 23, 24, 25 | **Taken** — DC3, RST3, DC1+2, RST1+2 |
| 26, 27 | **Taken** — encoder BTN and B (undeployed, but reserved by intent) |

Existing panels are **ILI9341**, not GC9A01 — the new displays need their own
init sequence, not a copy of `DisplayPanel._init()`.

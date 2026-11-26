# fire-sixel

The classic [DOOM PSX fire effect](https://fabiensanglard.net/doom_fire_psx/)
rendered live in your terminal — using Sixel graphics or the Kitty graphics
protocol, no external dependencies, pure Go standard library.

![algorithm](https://fabiensanglard.net/doom_fire_psx/propagate.gif)

## How the algorithm works

From Fabien Sanglard's article ("How DOOM fire was done", describing Samuel
Villarreal's PSX/N64 reverse engineering):

1. A framebuffer of values in `[0, 36]` covers the fire area. Each value
   indexes a 37-entry palette going from white (hot) through yellow, orange
   and red down to black (cold). The palette is the original one
   reverse-engineered from the PSX DOOM binary.
2. The framebuffer starts black, with a single white line (value 36) at the
   bottom — the "source" of the fire. This row is never updated.
3. Every frame, each pixel propagates its heat to the pixel above it with:
   - a **random decay** of 0 or 1 (`rand & 1`, matching the article's
     `spreadFire()`),
   - a **random sideways drift** of -1..+2 pixels (the article leaves
     wind as an exercise; here the drift is extended by a user-controlled
     wind value).

Heat rises, cools on the way, and dies — producing the fire.

## Requirements

- A terminal with graphics support:
  - **Kitty graphics protocol**: ghostty (1.4+ recommended), kitty, wezterm
  - **Sixel**: xterm (`xterm -ti vt340`), foot, mlterm, Windows Terminal (preview)
- No tmux in between unless you know how to make it pass escape sequences
  through (it swallows both protocols by default).
- Linux (uses `TIOCGWINSZ`/termios ioctls directly; no cgo, no deps).

## Build & run

```
go build -o fire-sixel .
./fire-sixel
```

The fire auto-sizes to fill your terminal window; `-scale` trades fire
resolution for pixel size (see Flags below).

## Keybindings

| Key        | Action                                          |
|------------|-------------------------------------------------|
| `←` / `→`  | wind left / right — nudges 0.25 px of drift per press, so it reacts gently (rate-limited key repeat) |
| `↑` / `↓`  | more / less heat (relights a burnt-out fire)    |
| `Home`     | max fire (relights the source if burnt out)     |
| `End`      | cut the fuel — the fire burns out gradually     |
| `b` / `g` / `s` / `r` | blue / green / smoke / original fire palette |
| `q`, `Ctrl-C` | quit                                        |

A status line at the top shows current wind (one decimal), heat and palette.

## Palettes

| Key | Name | Gradient (hot → cold) |
|---|---|---|
| `r` | fire | white → yellow → orange → red → black (the original PSX DOOM palette) |
| `b` | blue | white → pale blue → bright blue → deep blue → black |
| `g` | green | white → pale green → bright green → deep green → black |
| `s` | smoke | warm white → golden yellow → orange → red → single ash step → black |

The blue, green and smoke palettes are interpolated through hand-picked
gradient stops; the fire palette is the verbatim 37-color table from the
PSX DOOM reverse engineering. Switching is atomic and instant, even mid-frame.

## Flags

```
-fps int          frames per second (default 30)
-width int        screen width of the fire area in pixels (0 = auto)
-height int       screen height of the fire area in pixels (0 = auto)
-scale int        screen pixels per fire pixel: fire auto-resolution shrinks as
                  scale grows so the fire keeps filling the window (sixel zoom
                  is block-replicated, kitty scales via cells)
-protocol string  graphics protocol: auto, sixel, kitty (default auto)
-check            report supported graphics protocols and exit
-test             kitty: display a 2x2 red test image and exit
                  (bypasses the renderer; first stop when troubleshooting)
-show-errors      kitty: let the terminal report graphics errors (q=1)
                  and print them on exit
```

Examples:

```
./fire-sixel -fps 60              # native resolution, fast
./fire-sixel -width 300 -height 120 -scale 3   # 300x120 screen area, 100x40 fire, 3px blocks
./fire-sixel -protocol sixel      # force sixel even if kitty is available
./fire-sixel -width 320 -height 120
```

## Protocol support & auto-detection

`auto` (the default) probes the terminal at startup:

1. Sends a [kitty graphics protocol](https://sw.kovidgoyal.net/kitty/graphics-protocol/)
   query and waits for the `OK` acknowledgement.
2. If that fails, sends a primary device attributes request (`CSI c`) and
   checks for feature 4 (sixel) in the DA1 response.

Kitty wins if both are supported. Ghostty reports **no** sixel support by
design, so it always takes the kitty path.

### Troubleshooting

| Symptom | Check |
|---|---|
| Nothing renders at all | `./fire-sixel -check` — does it report kitty or sixel? |
| Kitty reported but no fire | `./fire-sixel -test` — does a red square appear? |
| Red square works, fire doesn't | run with `-show-errors` and check stderr after quitting |
| Using ghostty ≤ 1.3 | upgrade if possible; the renderer works around the old image-ID behavior either way |
| Inside tmux | both protocols are swallowed; run outside tmux |
| `image-storage-limit = 0` in ghostty config | this disables all image protocols |

## Implementation notes

- **Sixel encoding**: the framebuffer is split into 6-row bands; each used
  palette color gets a color select (`#n`) followed by one character per
  column whose 6 bits are the pixel on/off state (bit 0 = top row), offset by
  `0x3f`. The palette is re-sent every frame, so palette switches are instant.
- **Kitty encoding**: raw RGBA (`f=32`), base64, chunked at 4096 bytes with
  explicit `m=1` continuation chunks and `m=0` on the final chunk (ghostty
  rejects a keyless final chunk with "invalid data" — this was a fun bug).
  Each frame gets a fresh image ID and the previous one is deleted after the
  new frame is placed, which avoids relying on the image-ID replacement
  behavior that ghostty only fixed in 1.4.
- `-scale N` sets how many **screen pixels** one fire pixel occupies: the
  fire's resolution is its screen size ÷ N, so it gets coarser as N grows
  while occupying the same screen area. The image is never sent larger than
  the fire itself: kitty scales at draw time via `c=`/`r=` placement cells;
  sixel (which has no draw-time scaling) emits each fire pixel as an N×N
  block. `-width`/`-height` are **screen dimensions** of the fire area —
  the fire resolution is those ÷ N (e.g. `-width 300 -height 120 -scale 3`
  simulates a 100×40 fire drawn at 300×120 screen pixels).
- Rendering happens in the alternate screen buffer with a hidden cursor; the
  terminal is restored (including image cleanup: `a=d,d=A`) on quit.
- The palette switch (`b`/`g`/`s`/`r`) is atomic and takes effect mid-flight —
  no locks, no restart.

## Tests

```
go test ./...
```

Covers the probe response parsing, kitty preference when both protocols
exist, wind clamping and underflow, gradual burnout on `End`, and all four
palettes' structure (hot/cold endpoints, channel dominance per phase).

## References

- [How DOOM fire was done — Fabien Sanglard](https://fabiensanglard.net/doom_fire_psx/)
- [Samuel Villarreal's original codepen](https://codepen.io/svkaiser/pen/xXmOvY)
- [filipedeschamps/doom-fire-algorithm](https://github.com/filipedeschamps/doom-fire-algorithm)
  — popular playground of the same algorithm (note: its first implementation
  contains an off-by-decay write bug that smears the fire sideways; this repo
  follows the article's correct version)
- [Kitty graphics protocol specification](https://sw.kovidgoyal.net/kitty/graphics-protocol/)

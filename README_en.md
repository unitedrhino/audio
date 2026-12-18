# audio

<p align="center">
  <a href="README.md">简体中文</a> | <a href="README_en.md">English</a>
</p>

**Pure-Go real-time audio codecs and streaming transcoding — multi-format conversion across G.711 / G.722 / G.726 / LPCM / Opus / AAC-LC; no cgo, FFmpeg or system libopus on the core path.**

## What is audio?

`audio` is a set of pure-Go audio codec libraries for real-time media scenarios (camera ingestion, RTC, streaming gateways). The main entry point [`transcode`](transcode/transcode.go) composes per-stream conversions between input and output codecs: inputs are PCMA/PCMU, Opus, AAC, PCM (LPCM), G.722, G.726-32 RTP and AAC-LATM; outputs are PCMA/PCMU, Opus and AAC-LC. It only does frame-level encoding/decoding, sample-rate/channel conversion and audio frame clocking (PTS) — RTSP/RTP, SDP and file containers are the caller's job.

No cgo; builds and tests under `CGO_ENABLED=0`. It never spawns an `ffmpeg` subprocess and does not link FFmpeg runtime libraries (see [Licensing](#licensing-and-third-party-components) for the origin and license notes of the AAC tables). Each subpackage is a standalone codec with a clear boundary and can be used without `transcode`.

Decoding correctness is verified **byte-for-byte against real voice samples and independent reference decoders**: a CC0 voice corpus is checked in (origin and verification records in [`g722/testdata/README.txt`](g722/testdata/README.txt)); G.722 decoding matches an FFmpeg reference byte-for-byte, and G.726 matches the official ITU G.191 reference implementation byte-for-byte. See the G.726 provenance notes for the scope of reference comparisons; other components retain their respective upstream provenance and licenses.

## Features

- 🎙️ **Camera audio compatibility transcoding**: convert camera-typical G.711/G.726/G.722/LPCM tracks into AAC/Opus suitable for browser playback packaging, or into raw G.711 frames
- 🔄 **8-input × 4-output transcoding matrix**: one constructor, `transcode.New`, declares every conversion path; a single instance handles decode → resample/channel-map → encode
- ⏱️ **Complete PTS and delay semantics**: per-frame PTS advance, timestamp-continuity checks (`ErrTimestampDiscontinuity`), Opus pre-skip and AAC priming/trailing padding marked via valid-sample metadata (`ValidSamplesPerChannel`, `AACTrailer`)
- 🧵 **Per-stream instances, concurrency-friendly**: codec state, resample history and PTS counters live in the instance; run one instance per stream when transcoding concurrently
- 🚫 **Zero cgo, zero external processes**: pure Go end-to-end; no FFmpeg, no libopus, no system codecs required at build or run time (except the optional Linux-only purego libopus encoder path, see [Known limitations](#known-limitations))
- 🧪 **Real-voice verification**: CC0 real speech fixtures are built into the repository; built-in voice reference regressions run without FFmpeg
- 📖 **Traceable provenance**: relevant package docs and fixture notes document algorithm origin, reference implementations, fixture licenses and verification methods in its package doc and `testdata/README.txt`
- 🤝 **UnitedRhino ecosystem**: [unitedrhino/things](https://github.com/unitedrhino/things) (the UnitedRhino IoT platform) uses the same implementation lineage in its audio/video ingestion pipeline, see [Community](#community)
- 🎬 **Audio/video pairing**: pair with [unitedrhino/video](https://github.com/unitedrhino/video), the pure-Go H.264/H.265 codec, HEIC and H.265→H.264 transcoding library (RK3576 MPP hardware backend and multi-architecture SIMD), to build a complete pure-Go real-time audio/video stack

## Transcoding format matrix

Rows are inputs, columns are outputs; `✓` means `transcode.New` can build the combination, `—` means unsupported (including same-codec pass-through):

| Input \ Output | PCMA | PCMU | Opus | AAC-LC |
|---|:---:|:---:|:---:|:---:|
| PCMA | — | ✓ | ✓ | ✓ |
| PCMU | ✓ | — | ✓ | ✓ |
| Opus | ✓ | ✓ | — | ✓ |
| AAC | ✓ | ✓ | ✓ | — |
| PCM | ✓ | ✓ | ✓ | ✓ |
| G.722 | ✓ | ✓ | ✓ | ✓ |
| G.726-32 RTP | ✓ | ✓ | ✓ | ✓ |
| AAC-LATM | ✓ | ✓ | ✓ | ✓ |

The matrix lists the paths the constructor currently declares; it does not mean every sample rate, channel count or compression profile works. Outputs are limited to PCMA, PCMU, Opus and AAC-LC.

Input boundaries:

- **PCMA/PCMU**: 8 kHz, mono; input is the bare RTP payload (no RTP header), one sample per byte, and `Push` accepts any chunk size.
- **Opus**: input is a bare Opus packet, not Ogg/WebM; packet duration must be a positive multiple of 2.5 ms and at most 120 ms. Set channels with `OpusChannels` (default mono).
- **AAC**: input is a single bare AAC access unit without ADTS/LATM/container headers; an AudioSpecificConfig must be provided in `Config.ASC`. Only AAC-LC, mono/stereo, 1024 samples per channel per frame; HE-AAC/SBR, PS, PCE/unknown channel configurations are out of scope.
- **AAC-LATM**: each `Push` takes one complete AudioMuxElement; the matching ASC is required, and changing the AAC configuration mid-stream is an error.
- **PCM**: provide `InputSampleRate` and a valid `PCMFormat`; payloads must contain complete interleaved sample frames. For example, configure L16 input with `PCMFormat: pcm.FormatL16(1)`.
- **G.722**: timestamps advance on the 8 kHz RTP clock while decoded PCM is 16 kHz; each payload byte equals one RTP clock tick.
- **G.726**: only the RFC 3551 G726-32 RTP bit order is accepted; each input byte carries two 8 kHz samples. AAL2 packing is not accepted here.

Output defaults: Opus is fixed at 48 kHz with 20 ms frames; AAC defaults to 48 kHz and mono, the sample rate must be one of the 13 AAC-defined rates, and each AU carries 1024 samples per channel; G.711 output is 8 kHz mono with 160 samples (20 ms) per frame. G.711→Opus/AAC input is inherently 8 kHz mono and is not affected by the Opus/AAC output channel settings.

## Quickstart

### 1. Install

```bash
go get github.com/unitedrhino/audio/transcode
```

### 2. PCMA → AAC streaming transcoding

```go
package main

import (
    "bytes"
    "fmt"
    "time"

    "github.com/unitedrhino/audio/transcode"
)

func main() {
    stream, err := transcode.New(transcode.Config{
        Input: transcode.CodecPCMA, Output: transcode.CodecAAC,
        AACSampleRate: 48000, AACChannels: 1, AACBitrate: 64000,
    })
    if err != nil { panic(err) }
    fmt.Printf("ASC: %x\n", stream.AudioSpecificConfig())
    chunk := bytes.Repeat([]byte{0xd5}, 160)
    for i := 0; i < 50; i++ {
        frames, err := stream.Push(chunk, time.Duration(i)*20*time.Millisecond)
        if err != nil { panic(err) }
        for _, f := range frames {
            fmt.Printf("PTS=%v AU=%d bytes\n", f.PTS, len(f.Payload))
        }
    }
    tail, err := stream.Flush()
    if err != nil { panic(err) }
    for _, f := range tail {
        fmt.Printf("PTS=%v AU=%d bytes\n", f.PTS, len(f.Payload))
    }
    if trailer, ok := stream.AACTrailer(); ok {
        fmt.Printf("trailer: %+v\n", trailer)
    }
}
```

Key points: `Frame.Payload` is a bare AAC AU, not an ADTS frame; configure SDP or the container sample entry with the ASC returned by `AudioSpecificConfig()`, and handle AU boundaries, PTS, priming and trailing padding per the target muxing protocol.

### 3. Full example program

```bash
go run ./examples/pcma-to-aac
```

[examples/pcma-to-aac](examples/pcma-to-aac/main.go) is a zero-argument demo: it generates one second of sine-wave PCMA, transcodes each frame to AAC, flushes and decodes the result to check non-silence, and prints the ASC, frame count and peak sample. This synthetic loopback is not a substitute for real-voice validation.

## Streams, PTS, delay and error boundaries

- Create and own one `*transcode.Stream` per media stream. Codec state, resampler history, buffers and PTS counters live inside the instance; instances are **not concurrency-safe** — a single instance must be driven by one calling sequence in temporal order. For concurrent streams, use one instance per stream.
- `pts` in `Push(payload, pts)` is the media time of the first sample of the chunk. The first chunk establishes the time origin; later chunks must be continuous, with at most one input sample period of tolerance. `ExpectedInputPTS()` reports the next expected time; on a discontinuity, `ErrTimestampDiscontinuity` becomes a sticky error for that instance — discard it and `New` a fresh stream.
- AAC output carries 1024 samples per channel per frame; encoder priming is 1024 samples, about 21.33 ms at 48 kHz. The Opus output pre-skip is exposed via `Frame.CodecDelaySamples` (312 samples ≈ 6.5 ms on this transcoder's 48 kHz encoding path). `Frame.PTS` sits on the decode timeline that includes encoder priming; `ValidSamplesPerChannel`/`ValidSamplesKnown` mark the valid media samples within a frame. Priming of Opus/AAC/LATM inputs is not trimmed automatically when unknown; only when the caller knows the input delay should it fill `InputCodecDelaySamples` (per-channel samples at the input rate; explicit `0` means confirmed zero delay, nil means unknown). After `Flush`, `AACTrailer()` reports the AAC output's actual samples, delay and padding.
- When resampling, the 128-tap sinc interpolation waits for up to 64 future input samples — about 8 ms of filter look-ahead for 8 kHz PCMA input. `Flush` flushes that history and extrapolates the missing tail from the last sample. This look-ahead is a different concept from encoder priming; total wall-clock latency also depends on upstream packet chunking and consumer buffering, so PTS should not be read as real-time output delay.
- `Flush` flushes the resampler and encoder and pads the trailing partial AAC frame; padding is not valid audio — handle it via valid-sample metadata and the trailer. A repeated `Flush` returns empty; `Push` after `Flush` returns `ErrClosed`. After a failed `Push`/`Flush` conversion the instance must be discarded; `Reset` does not clear sticky errors.

## Implementation paths and runtime dependencies

`transcode` calls the Go packages in this repository (`aac`, `opus`, etc.). It never spawns an `ffmpeg` subprocess, uses no cgo, and depends on neither system FFmpeg nor libopus.

Do not confuse `opus.NewEncoder` with `opus.NewPuregoEncoder`: the former is the pure-Go implementation based on `go-opus`; the latter is a Linux-only `purego` dynamic-call path — it compiles without cgo but needs a system `libopus` at runtime (override the path with `OPUS_PUREGO_LIB`) and fails explicitly when the library is missing instead of silently degrading. `transcode.New` does not use `NewPuregoEncoder`.

How integrators choose engines and fallbacks is the caller's policy: this library never probes the environment, never switches implementations silently, and never decides for the caller whether to fall back to another transcoding engine.

## Package layout

| Path | Role |
|---|---|
| `transcode/` | Composition entry: `transcode.New(Config)` declares input/output codecs; one instance does decode → resample/channel-map → encode and frame clocking |
| `aac/` | AAC-LC bare access unit frame-level codec + AudioSpecificConfig handling |
| `opus/` | Unified pure-Go Opus codec (`go-opus` port + runtime SIMD dispatch; an optional Linux purego path calls system libopus) |
| `g711/` | G.711 A-law/μ-law and 16-bit LPCM streaming codec |
| `g722/` | G.722 64 kbit/s RTP payload decoder (8 kHz RTP clock / 16 kHz PCM) |
| `g726/` | G.726-32 ADPCM streaming decoder with explicit RTP / AAL2 packing |
| `latm/` | Restricted MPEG-4 LATM AudioMuxElement demuxer (ASC + bare AUs) |
| `pcm/` | LPCM sample-format normalization: L8/L16/L24/S16LE, endianness/sign/channels → s16le interleaved PCM |
| `resample/` | Windowed-sinc streaming resampler (128 taps) + mono/stereo conversion |
| `examples/pcma-to-aac/` | PCMA → AAC one-command demo (public API only) |
| `*/testdata/` | CC0 real-voice fixtures and reference data (built into tests, full offline runs) |

`transcode` composes the codecs and `resample`; `latm` also reuses ASC validation from `aac`. Each codec package handles only its own format and knows nothing about RTSP/RTP/SDP or containers; `transcode` is the only composition layer.

## Real-world validation

Decoding correctness is checked against real corpus and independent references, not just synthetic fixtures:

- **G.722**: CC0 real voice (Wikimedia Commons, LL-Q1860 (eng)-Grendelkhan-speaking) encoded to 64 kbit/s G.722 with FFmpeg 7.1.5; the Go decoder's output matches the independent FFmpeg decode **byte-for-byte**
- **G.726-32**: arithmetic written independently from ITU-T G.726 (12/90) clause 4; the linear reconstruction matches the official ITU-T G.191 STL reference **across all 32,768 bytes** (the restricted official test sequence is not redistributed with this repo); both RTP and AAL2 packing verified against CC0 voice fixtures at SNR ≥ 30 dB
- **AAC-LATM**: an independent LOAS/LATM reference stream generated from CC0 voice via the FFmpeg AAC-LC encoder; demux + AAC decode matches the reference PCM in energy magnitude
- **PCMA → AAC**: deterministic-signal tests cover chunking, PTS advance and Flush padding
- Core voice regressions run offline using built-in `testdata/` fixtures. Optional independent FFmpeg decoding, system libopus or external reference-vector tests have separate requirements documented in the test sources.

Fixture origins, hashes and verification records: [`g722/testdata/README.txt`](g722/testdata/README.txt) and [`g726/testdata/README.txt`](g726/testdata/README.txt).

## Quality assurance

| Dimension | Gate | Status |
|---|---|---|
| G.722 decode | byte-for-byte vs independent FFmpeg decode | **byte-exact** |
| G.726-32 decode | byte-for-byte vs ITU-T G.191 reference linear reconstruction + CC0 voice ≥30 dB SNR | full match |
| LATM demux | independent LOAS reference stream + AAC decode energy comparison | magnitude match |
| PCMA→AAC | deterministic-signal tests (chunking/PTS/Flush) | PASS |
| G.711/PCM output | CC0 voice, multiple inputs → PCMA/PCMU vs independent references | PASS |
| Opus | bit-exact tests + SIMD dispatch regression | PASS |
| Reproducibility | built-in voice fixtures and references, offline runs | standalone; optional external reference tests are separately documented |

## Performance

Microbenchmarks and pipeline-level resource records live in [PERFORMANCE.md](PERFORMANCE.md). Key points and boundaries:

- The 48 kHz Opus single-frame encode/decode microbenchmark (`CGO_ENABLED=0`, single logical CPU), its environment and three-run results are in PERFORMANCE.md
- Historical long-window resource records of the camera pipeline (G.726/G.722/L16 → AAC played in a browser) are also preserved in PERFORMANCE.md
- **Microbenchmarks have been rerun in the standalone module, but these numbers are not capacity measurements**: the microbenchmark covers a single codec function call, and the pipeline records come from single-stream observations in the integrated monorepo environment; do not extrapolate concurrent-stream counts. The pending 4 GB dual-stream acceptance design is in PERFORMANCE.md

## Known limitations

- Frame-level codecs, resampling and PTS only: no RTSP/RTP packetization, no SDP negotiation, no file containers, no playback
- AAC is AAC-LC mono/stereo with 1024-sample frames only; HE-AAC/SBR/PS, 960-sample frames, PCE/multichannel are explicitly rejected
- Opus encoding is fixed to the 48 kHz CELT-only path (go-opus's 16 kHz encoding quality did not pass); 16 kHz SILK/WB encoding has a separate Linux-only purego path that needs system libopus at runtime and fails loudly when missing; `transcode.New` never uses it
- G.726 supports only the 32 kbit/s rate; the `transcode` pipeline accepts only the RFC 3551 RTP packing (the underlying `g726` package also supports AAL2)
- Sticky-error semantics: after a timestamp discontinuity or conversion failure the instance must be discarded and rebuilt; `Reset` does not clear errors
- The AAC numeric tables are a data-only extraction of FFmpeg's aactab.c whose licensing obligations are pending legal review (next section); codec patents (AAC, G.726, …) are a separate matter from source licenses — no patent search or legal assessment has been done

## Licensing and third-party components

This repository's own code is released under **Apache-2.0** (see [LICENSE](LICENSE)). **Not every file originates from this project, and the project is not free of third-party code**: the upstream sources and licenses of each codec implementation are listed below. Keep the corresponding notices when redistributing and confirm the obligations yourself:

| Component | Upstream | License | Notes |
|---|---|---|---|
| `opus` | [tphakala/go-opus](https://github.com/tphakala/go-opus) (bit-exact Go port of libopus) + [tphakala/simd](https://github.com/tphakala/simd) | go-opus: BSD-3-Clause (carries Xiph.Org et al. libopus notices); simd: MIT | Compile-time dependency; SIMD kernels dispatched at runtime |
| `aac` | [colespringer/waxflow](https://github.com/colespringer/waxflow) | upstream states MIT | AAC encode/decode logic independently implemented; **exception**: the Huffman value tables and scalefactor band tables come from FFmpeg n9.0 `aactab.c` (whose header states LGPL-2.1-or-later), described upstream as a data-only artifact. The extraction and redistribution obligations of the tables are **pending legal confirmation**; origin, commit and hash records in [`aac/doc.go`](aac/doc.go) |
| `g722` | derived from [shenjinti/go722](https://github.com/shenjinti/go722) | BSD-2-Clause + CMU unrestricted-use notice + Steve Underwood public-domain declaration | only the pure-Go decoding algorithm is kept; full license text shipped as [`g722/LICENSE`](g722/LICENSE) |
| `g711` / `latm` | [bluenviron/mediacommon](https://github.com/bluenviron/mediacommon) | MIT | g711 reuses its codec tables; latm calls its public demuxing API behind strict subset checks |
| `g726` | implemented independently from the ITU-T G.726 standard | — (own implementation) | aligned byte-for-byte with the official G.191 STL reference without copying its source; whether the reference's license creates obligations for this implementation requires separate review |
| `pcm` / `resample` / `transcode` | own implementation | — | — |
| Test fixtures | Wikimedia Commons CC0 voice | CC0 1.0 | origin and verification in testdata/README.txt |

**Patent licensing / territorial patent risk of codecs (AAC included) differs from source-code licenses**; this project has done no patent search or legal assessment. Confirm before commercial redistribution.

## References

- RFC 3551 (RTP audio/video payloads: PCMA/PCMU/G726-32/L8/L16), RFC 3190 (L24), ITU-T I.366.2 Annex E (AAL2 packing)
- ITU-T G.711 / G.722 / G.726 (12/90); ITU-T G.191 STL (official reference implementation)
- RFC 6716 (Opus); ISO/IEC 14496-3 (AAC / AudioSpecificConfig / LATM)
- Alignment references: independent FFmpeg decodes (test-time cross-checks only, not a runtime dependency), the ITU-T G.191 G.726 module

## Contributing

PRs welcome. `go test ./...` must pass — the suite includes CC0 real-voice and byte-level reference gates that keep decoding honest.

## Community

Join us in any of these ways:

- Issues / PRs: this repository
- ⭐ Star our IoT platform [unitedrhino/things](https://github.com/unitedrhino/things) — **UnitedRhino, the AI · IoT · SaaS foundation**: connect devices in minutes, debug them with your own AI (Skills / CLI), and combine device data with business tools to build AI applications, then grow them into customer-facing SaaS, industry apps and smart terminals. Free basic edition, private deployment supported. Website: [unitedrhino.com](https://www.unitedrhino.com/zh-CN)
- 🎬 Audio/video pairing: [unitedrhino/video](https://github.com/unitedrhino/video) — pure-Go H.264/H.265 codecs, HEIC and H.265→H.264 streaming transcoding
- Follow our WeChat Official Account (云物通科技) for release updates and audio/video transcoding write-ups:

<p align="center">
  <img src="assets/wechat-official-account.jpg" alt="WeChat Official Account QR code" width="200"/>
</p>

## License

This repository's own code is Apache-2.0, see [LICENSE](LICENSE); subpackages carry their own upstream provenance and third-party licenses — see [Licensing and third-party components](#licensing-and-third-party-components) and distribute accordingly.

G.726 32 kbit/s decoder: sources and verification notes

Scope
-----
This package independently implements the 32 kbit/s (4 bits/sample) G.726
linear-PCM decoder. No third-party codec source code is copied. Input is raw
payload without an RTP header; callers select RTP or AAL2 packing explicitly.
Output is mono 8 kHz signed 16-bit little-endian PCM.

Standards and numerical verification
------------------------------------
- ITU-T G.726 (12/90), official record and freely available PDF:
  https://www.itu.int/rec/T-REC-G.726-199012-I/en
  Appendix II describes the digital test sequences but notes they are
  distributed separately; the PDF itself contains no vectors.
- ITU-T G.191 (2024-05) official software bundle, inspected locally
  (https://www.itu.int/rec/T-REC-G.191-202405-S/en). Its G.726 module ships
  `src/g726/test_data/i32` and `ri32fa.o`; the module's `readme.ts` is absent,
  so these are reported as the official G.191 G.726 module corpus rather than
  asserted to be the exact Appendix II diskette sequence.
- The official G.191 C demo (`g726demo`) decoded `i32` (one 4-bit codeword per
  little-endian 16-bit word) in 32 kbit/s A-law `adlo` mode and matched
  `ri32fa.o` byte-for-byte (32,768 bytes), confirming the local tool chain.
  The official `adlo` output is an 8-bit A-law word inside a 16-bit container,
  not linear s16 PCM; the standard linear reconstruction was compared instead
  by exposing SR<<2 from the C reference (a temporary local patch, not
  redistributed). This Go implementation reproduced that linear reference
  byte-for-byte across all 32,768 output bytes (16,384 samples).
- The restricted ITU data was used from a temporary directory only, is not
  included in this repository, and must not be redistributed.
- RFC 3551 §4.5.4 (RTP G726-32): https://www.rfc-editor.org/rfc/rfc3551.html
- ITU-T I.366.2 Annex E (AAL2): https://www.itu.int/rec/T-REC-I.366.2-200011-I/en

Implementation lineage and licensing
------------------------------------
- The arithmetic was written from G.726 clause 4 and aligned to the official
  G.191 bit-level reference (`src/g726/g726.c`, ITU-T Software Tools General
  Public License). No G.191 source text is included in this package; the
  alignment was done against locally fetched temporary copies during
  development, and numerical conformance is fixed by the byte-exact offline
  comparison described above plus this note. Whether the reference license
  creates obligations for this implementation requires a separate review;
  absence of copied source text alone is not a license-clearance conclusion.
- The Sun Microsystems G.721 reference
  (https://raw.githubusercontent.com/Distrotech/sox/master/src/g721.c) header
  states the code is “provided for unrestricted use” and may be copied or
  modified without charge; this package does not copy its source text.
- winscripter G726Library (MIT, https://github.com/winscripter/G726Library)
  was reviewed as a secondary reference; its current `G726Context.Update`
  assigns instead of accumulating the A[0] ±192 update, so it is not used as
  a golden implementation.
- FFmpeg 7.1.5 (LGPL) is used only as an independent cross-check via checked-in
  voice fixtures; no FFmpeg code is used.
- No G.726 patent/IPR search was performed; this note addresses source and
  test-data copyright/license provenance only.
- Scope distinction: the package tests and checked-in fixtures cover decoder
  frame/unit behavior. A separate avsvr integration was observed through a
  local isolated ZLM, as recorded below; that observation does not turn these
  fixtures into an end-to-end test or establish browser/device support.

Local isolated ZLM observations (2026-12-04)
-------------------------------------------
Using a looped short real-voice clip with synthetic H.264 in the local isolated
ZLM setup, G726-32 RTP -> AAC with a WS-FLV target ran for approximately 60
seconds; timing was observed over RTSP and decoding used HTTP-FLV, not WebSocket:
- Source RTP: 237 packets; derived side: 2,820 packets.
- Source and derived counts each had 0 sequence gaps, 0 reordering, 0 reader
  loss, and 0 capture drops.
- 2,773 AAC access units covered 59.157 seconds; independent FFmpeg decode
  covered 59.446 seconds (0.289 seconds difference) and was non-silent.

A subsequent run established an actual WS-FLV WebSocket and captured about
120 seconds of decodable H.264/AAC. The decoded audio was non-silent; three
AAC tag timestamp intervals were approximately 197-211 ms and the maximum
H.264 tag interval was approximately 958 ms. Their origin and user-visible
impact remain under investigation; this is not a seamless-playback or browser
verification. Details are recorded in TASK-166.

The G726 -> Opus WebRTC-target scenario was checked only by reading the derived
RTSP output and independently decoding it with FFmpeg; it was non-silent, but
no real WebRTC negotiation/transport or browser playback was tested. Both
scenarios cleaned up the derived stream after stopping and retained the source.
These were not physical-camera tests and do not establish 4 GiB KVM behavior,
10-minute stability, AV synchronization, or codec license clearance. The voice
source page subsequently confirmed CC0 1.0; no G.726 patent/IPR search was
performed.

CC0 real-voice fixtures
-----------------------
Same recorded voice as `../../g722/testdata/voice_cc0.wav`
(LL-Q1860 (eng)-Grendelkhan-speaking.wav, recorded by Grendelkhan; upstream
license note and caveats in `../../g722/testdata/README.txt`). FFmpeg 7.1.5
generated the encoded streams and independent decodes; `voice_cc0_aal2.g726`
is the bytewise nibble-swap of the RTP stream. The offline Go regression
decodes both directions, checks uninterrupted and multi-call decoding produce
identical PCM, and requires at least 30 dB SNR against FFmpeg's decode.

The Commons file page was checked on 2026-12-04 and explicitly states CC0 1.0
for this recording. See `../../g722/testdata/README.txt` for the source URL and
original file hash; this does not resolve codec licensing or patent questions.

Fixture SHA-256
---------------
voice_cc0_rtp.g726   693bae3b81b3b7eaa81eb8ac3453bf1ea3d13f37c685f4cf8058f3077624027b
voice_rtp_ref.pcm    aabe2bd481b65afee0cfc483066cff747f9823483162f1d2c6a2734adcc1e5e3
voice_cc0_aal2.g726  4237609212a3da828e052877acd5a67b18bc3070c305b4f5c8d34bc2a621c9fd
voice_aal2_ref.pcm   aabe2bd481b65afee0cfc483066cff747f9823483162f1d2c6a2734adcc1e5e3

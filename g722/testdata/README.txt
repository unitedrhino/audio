G.722 decoder reference fixtures

Voice source
------------
Title: LL-Q1860 (eng)-Grendelkhan-speaking.wav
Speaker/recorder: Grendelkhan
Commons record: https://commons.wikimedia.org/w/index.php?curid=146323618
Original download:
https://upload.wikimedia.org/wikipedia/commons/0/0a/LL-Q1860_%28eng%29-Grendelkhan-speaking.wav
The existing source note records the file-specific license as CC0 1.0. The
Openverse audio search API independently returned CC0 1.0 for this exact title
and Commons curid 146323618:
https://api.openverse.org/v1/audio/?q=LL-Q1860%20Grendelkhan%20speaking
CC0 deed: https://creativecommons.org/publicdomain/zero/1.0/
The Commons file page was checked on 2026-12-04 and explicitly states CC0 1.0:
https://commons.wikimedia.org/wiki/File:LL-Q1860_(eng)-Grendelkhan-speaking.wav
Earlier HTTP 429 responses were rate limits and are not license evidence.

The voice_cc0.wav file is the unmodified original download (48 kHz, mono, signed
16-bit PCM, 0.845333 seconds). A fresh download on 2026-12-04 matched its SHA-256
below byte-for-byte. Attribution is retained here although CC0 does not require it.

FFmpeg reference generation
---------------------------
Generated with FFmpeg 7.1.5-0+deb13u1. The first command converts the real
voice source to 64 kbit/s G.722 (16 kHz codec PCM; RTP timestamp clock is 8 kHz).
The second independently decodes that G.722 stream to raw mono s16le PCM at 16 kHz.

    ffmpeg -hide_banner -nostdin -loglevel error -y -i voice_cc0.wav -ac 1 -ar 16000 -c:a g722 -b:a 64k -f g722 voice_cc0.g722
    ffmpeg -hide_banner -nostdin -loglevel error -y -f g722 -i voice_cc0.g722 -ac 1 -ar 16000 -c:a pcm_s16le -f s16le voice_ffmpeg_ref.pcm

The regression test decodes voice_cc0.g722 with the Go implementation and
compares every output byte with voice_ffmpeg_ref.pcm. It does not invoke FFmpeg;
the source voice, encoded stream and independent decoded reference are checked in
so package tests remain offline and reproducible.

SHA-256
-------
07788e4e92c4f38c33a2dacf1c7707fb9d3684be16528e5e6e6b7550c94684a2  voice_cc0.wav
5d3090561b12722f4da4fd7a9bd98c1d85727e0a03b9d8185001cc920906f9a1  voice_cc0.g722
8ff1ad0e362362919afecd014951dfdba62e200ef73797c85aff7000407a27a6  voice_ffmpeg_ref.pcm

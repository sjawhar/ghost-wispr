// Audio worklets of the phone page. Mic: the microphone at the context's rate
// to 16 kHz PCM16 frames of 20 ms, each with the context time of its first
// sample, plus a level for the local pause. Player: 24 kHz PCM16 from the
// server to the context's rate, counting the frames it has played of each
// generation (a flush starts a new one), with the context time each count
// was reached by. Both times are on the one context clock (currentTime), so
// the server can place Sami's words against the end of what he heard.
const MIC_RATE = 16000;
const SPEAKER_RATE = 24000;

class Mic extends AudioWorkletProcessor {
  constructor() {
    super();
    this.step = sampleRate / MIC_RATE; // input samples per output sample
    this.pos = 0;
    this.prev = 0;
    this.buf = new Int16Array(320);
    this.n = 0;
    this.at = 0; // the context time of this.buf's first sample
    this.sum = 0;
    this.count = 0;
  }
  process(inputs) {
    const ch = inputs[0] && inputs[0][0];
    if (!ch) return true;
    for (let i = 0; i < ch.length; i++) {
      this.sum += ch[i] * ch[i];
      this.count++;
    }
    // Linear resampling: this.pos is the next output sample's place in this block.
    while (this.pos < ch.length) {
      const k = Math.floor(this.pos);
      const f = this.pos - k;
      const a = k === 0 ? this.prev : ch[k - 1];
      const b = ch[k];
      const v = k === 0 && f === 0 ? this.prev : a + (b - a) * f;
      // currentTime is the context time of this block's first sample.
      if (this.n === 0) this.at = currentTime + this.pos / sampleRate;
      this.buf[this.n++] = Math.max(-1, Math.min(1, v)) * 32767;
      if (this.n === 320) {
        this.port.postMessage(
          { pcm: this.buf.buffer, at: this.at, level: Math.sqrt(this.sum / Math.max(1, this.count)) },
          [this.buf.buffer],
        );
        this.buf = new Int16Array(320);
        this.n = 0;
        this.sum = 0;
        this.count = 0;
      }
      this.pos += this.step;
    }
    this.pos -= ch.length;
    this.prev = ch[ch.length - 1];
    return true;
  }
}

class Player extends AudioWorkletProcessor {
  constructor() {
    super();
    this.step = SPEAKER_RATE / sampleRate; // source samples per output sample
    this.q = [];
    this.off = 0; // fractional place in this.q[0]
    this.gen = 0;
    this.played = 0; // source frames rendered of this.gen
    this.paused = false;
    this.blocks = 0;
    this.last = 0;
    // idle counts the output samples of this.gen the player played nothing
    // of what it was sent for, an underrun or a pause, once the
    // generation's first audio came (fed). Every play report sends it, in
    // seconds: the server bounds the start of a clip by a report's stamp
    // less the frames it counts and that time (Sol's eleventh review,
    // finding 2).
    this.idle = 0;
    this.fed = false;
    // The context's base and output latencies, in seconds, as the page
    // reads them (a latency message); null for one the browser does not
    // give.
    this.base = null;
    this.output = null;
    this.port.onmessage = (e) => {
      const m = e.data;
      if (m.type === "pcm") {
        this.q.push(new Int16Array(m.data));
        this.fed = true;
      } else if (m.type === "flush") {
        this.port.postMessage({ type: "flushed", gen: this.gen, frames: this.played });
        this.q = [];
        this.off = 0;
        this.gen = m.gen;
        this.played = 0;
        this.paused = false;
        this.idle = 0;
        this.fed = false;
      } else if (m.type === "reset") {
        // A new call's speaker counts from generation 0.
        this.q = [];
        this.off = 0;
        this.gen = 0;
        this.played = 0;
        this.paused = false;
        this.idle = 0;
        this.fed = false;
      } else if (m.type === "pause") this.paused = m.on;
      else if (m.type === "latency") {
        const num = (v) => (typeof v === "number" && Number.isFinite(v) && v >= 0 ? v : null);
        this.base = num(m.base);
        this.output = num(m.output);
      }
    };
  }
  sample() {
    while (this.q.length && this.off >= this.q[0].length) {
      this.off -= this.q[0].length;
      this.q.shift();
    }
    if (!this.q.length) return null;
    const b = this.q[0];
    const k = Math.floor(this.off);
    const f = this.off - k;
    const a = b[k] / 32768;
    const nextBuf = k + 1 < b.length ? b : this.q[1];
    const nk = k + 1 < b.length ? k + 1 : 0;
    const c = nextBuf ? nextBuf[nk] / 32768 : a;
    return a + (c - a) * f;
  }
  process(_, outputs) {
    const o = outputs[0][0];
    for (let i = 0; i < o.length; i++) {
      if (this.paused) {
        o[i] = 0;
        if (this.fed) this.idle++;
        continue;
      }
      const v = this.sample();
      if (v === null) {
        o[i] = 0;
        if (this.fed) this.idle++;
        continue;
      }
      o[i] = v;
      const before = Math.floor(this.off);
      this.off += this.step;
      this.played += Math.floor(this.off) - before;
    }
    // Every 16 blocks (about 43 ms at 48 kHz), played or not: the server
    // counts a page that stops reporting as gone, and takes a clip as heard
    // only once a report's now passes the audible time of its last frame.
    // frames is the raw count of source frames rendered, which paces the
    // server (Sol's ninth review, finding 8: a count less the output
    // latency froze at 0 on a slow output). now is the context time of
    // this block's end, by which the frames counted were rendered, and at
    // when the last of them is audible: now plus the base and output
    // latencies, each as far as the browser gives it (finding 3). idle is
    // the generation's idle time, in seconds.
    if (++this.blocks % 16 === 0) {
      const now = currentTime + o.length / sampleRate;
      const at = now + (this.base || 0) + (this.output || 0);
      this.port.postMessage({ type: "played", gen: this.gen, frames: this.played, queued: this.q.length, now, at, idle: this.idle / sampleRate });
    }
    return true;
  }
}

registerProcessor("mic", Mic);
registerProcessor("player", Player);

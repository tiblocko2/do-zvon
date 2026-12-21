// Browser resamples the input/output devices to the context's 8 kHz clock.
// Playout starts after 40 ms. Bound latency when the network stalls.
class LocalAudio extends AudioWorkletProcessor {
  constructor() {
    super();
    this.frame = new Int16Array(160);
    this.used = 0;
    this.queue = new Int16Array(1600);
    this.read = 0;
    this.available = 0;
    this.playing = false;
    this.port.onmessage = ({ data }) => {
      const size = this.queue.length;
      for (const sample of data) {
        if (this.available === size) {
          this.read = (this.read + 1) % size;
          this.available--;
        }
        this.queue[(this.read + this.available) % size] = sample;
        this.available++;
      }
    };
  }

  process(inputs, outputs) {
    const input = inputs[0][0];
    const output = outputs[0][0];
    if (this.available >= 320) this.playing = true;
    for (let i = 0; i < output.length; i++) {
      if (this.playing && this.available) {
        output[i] = this.queue[this.read] / 32768;
        this.read = (this.read + 1) % this.queue.length;
        this.available--;
      } else {
        this.playing = false;
        output[i] = 0;
      }
      this.frame[this.used++] = Math.round(Math.max(-1, Math.min(1, input?.[i] || 0)) * 32767);
      if (this.used === this.frame.length) {
        this.port.postMessage(this.frame.buffer);
        this.used = 0;
      }
    }
    return true;
  }
}
registerProcessor('local-audio', LocalAudio);

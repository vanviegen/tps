import A from 'aberdeen';
import * as S from 'staffa';
import { base64 } from './attach.ts';
import { $state, send, watch } from './conn.ts';
import { cmd } from './util.ts';

/**
 * VOICE — talking with a project's chief (see daemon/chief.go) hands-free, the
 * screen out of sight. It lives beside the pages, so going elsewhere in the
 * dashboard keeps the conversation going.
 *
 * Listening: the microphone runs all along, and speech is told from silence
 * by its loudness against the room's (see frame). Each stretch of speech is
 * transcribed by the project's host, as dictation is, and added to what is
 * being said to the chief: the chief composer's text, which the user can
 * type in as well. A batch ending on the word "engage" is sent, and one
 * ending on "exit" ends the conversation, leaving the rest in the composer.
 *
 * Speaking: what the chief says waits in the daemon a part at a time, and
 * is taken from there when it is spoken, never sooner. That is only while the
 * user is not talking and has nothing unsent: what comes in meanwhile chimes
 * (see ding), and waits. A reply replaces what of the one before was not
 * spoken yet, so the chief never says what is outdated first. The host has
 * OpenRouter voice it (see Speak in daemon/dictation.go), the part first in
 * line while the one before it plays.
 *
 * Talking over it cuts it off; the chief is told what was heard of the part
 * (see chiefCut), unless what cut it off was no words at all, or the speaker's
 * own echo, which has it carry on where it was.
 *
 * A batch sent sounds a short step up (see sent), so that it is known to be
 * on its way.
 *
 * A soft tick every few seconds says that the conversation is on, and that
 * the chief may speak up by itself: it gets to hear what happens in the
 * project's tasks.
 */
export const $voice = A.proxy({ pid: '', hearing: false, transcribing: 0, speaking: false });

/** What the user has for each chief and not sent yet: the chief composer's text, which speech adds to. */
export const $drafts = A.proxy({} as Record<string, string>);

/** Silence this long ends a stretch of speech. */
const HANGOVER_MS = 900;
/**
 * A stretch no longer than GUESS_MAX_MS (an "engage", say) is sent to be
 * transcribed after a pause of only GUESS_MS, and ends once its words are in,
 * unless speech went on meanwhile: then they are dropped, and the longer
 * stretch is sent once it pauses again.
 */
const GUESS_MS = 300;
const GUESS_MAX_MS = 2500;
/** What came just before the speech was heard to start, which holds its first sound. */
const PREROLL_MS = 400;
/** Speech this long is transcribed without waiting for a pause. */
const MAX_SEGMENT_MS = 30_000;
/** Less loud sound than this in a stretch is a noise, not words. */
const MIN_SPEECH_MS = 250;
/** Loudness below this is never speech, however quiet the room. */
const MIN_LEVEL = 0.01;
/** How slowly the room's loudness follows it up: it gets about two thirds of the way in this time. */
const FLOOR_RISE_MS = 3000;
const TICK_MS = 3000;

/** The voice conversation under way: the microphone and what listens to it. */
let session: { pid: string; close: () => void } | undefined;

/** Start talking with the project's chief, ending any conversation with another. */
export async function startVoice(pid: string): Promise<void> {
	stopVoice();
	try {
		session = await listen(pid);
		$voice.pid = pid;
	} catch (e) {
		S.toast({ title: 'Voice', message: (e as Error).message, type: 'danger' });
	}
}

export function stopVoice(): void {
	session?.close();
	session = undefined;
	stopSpeaking();
	cutOff = undefined;
	Object.assign($voice, { pid: '', hearing: false, transcribing: 0, speaking: false });
}

// The daemon holds what the chief says for a voice to speak while one watches
// (see watchL in daemon/chief.go), and writes it into the log once none does.
A(() => {
	const pid = $voice.pid;
	if (!pid) return;
	watch(pid, 'voice');
	// What the chief has to say is spoken once the user leaves room for it,
	// and chimes while they do not.
	const known = new Set<string>();
	A(() => {
		const unsaid: Part[] = $state.projects[pid]?.chief?.unsaid ?? [];
		const fresh = unsaid.filter(part => !known.has(part.id));
		for (const part of fresh) known.add(part.id);
		if (unsaid[0] && ahead?.id !== unsaid[0].id) ahead = { id: unsaid[0].id, voice: voiceOf(pid, unsaid[0].text) };
		if (!unsaid.length || $voice.speaking) return;
		if ($voice.hearing || $voice.transcribing || ($drafts[pid] ?? '').trim()) {
			if (fresh.length) ding();
			return;
		}
		void speakNext(pid);
	});
	const timer = setInterval(() => {
		if (!A.peek(() => $voice.speaking || $voice.hearing)) tick(!!A.peek(() => $state.projects[pid]?.chief?.working));
	}, TICK_MS);
	A.clean(() => clearInterval(timer));
});

// --- listening ---

/**
 * Hands the microphone's sound to the page in frames of 1024 samples. It has
 * no output, so nothing of it is heard.
 */
const FRAMES = `registerProcessor('tps-frames', class extends AudioWorkletProcessor {
	constructor() { super(); this.buf = new Float32Array(1024); this.n = 0; }
	process([input]) {
		const ch = input[0];
		if (ch) for (let i = 0; i < ch.length; i++) {
			this.buf[this.n++] = ch[i];
			if (this.n === this.buf.length) { this.port.postMessage(this.buf.slice()); this.n = 0; }
		}
		return true;
	}
});`;

/** The page's audio, kept from one conversation to the next: a processor is registered with it once. */
let audio: AudioContext | undefined;
let framesAdded: Promise<void> | undefined;

async function listen(pid: string): Promise<{ pid: string; close: () => void }> {
	// Resumed first, while the click that started this still counts as one.
	audio ??= new AudioContext();
	const resumed = audio.resume();
	framesAdded ??= addFrames(audio);
	await Promise.all([resumed, framesAdded]);
	const stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } });
	const rate = audio.sampleRate;
	const source = audio.createMediaStreamSource(stream);
	const node = new AudioWorkletNode(audio, 'tps-frames', { numberOfOutputs: 0 });
	source.connect(node);

	// The room's loudness, followed down at once and up over seconds, so that
	// speech does not count as the room before it has been heard to start.
	let floor = MIN_LEVEL / 3;
	let before: Float32Array[] = []; // the frames before speech started, as far back as PREROLL_MS
	let speech: Float32Array[] | undefined; // the stretch of speech being heard
	let loud = 0; // ms of loud sound: in a row before speech starts, in all within it
	let quiet = 0; // ms of quiet in a row, within speech
	let guess: Promise<unknown> | undefined; // the words of the stretch so far, sent at a short pause (see GUESS_MS)
	const frameMs = 1024 / rate * 1000;
	const transcribe = (frames: Float32Array[]) => cmd('transcribe', { pid, audio: base64(wav(frames, rate)), format: 'wav' });
	const end = (words: Promise<unknown>) => {
		speech = guess = undefined;
		loud = 0;
		$voice.hearing = false;
		heardIn(pid, words);
	};
	node.port.onmessage = ({ data }: MessageEvent<Float32Array>) => {
		let sum = 0;
		for (const x of data) sum += x * x;
		const level = Math.sqrt(sum / data.length);
		// While the chief speaks, the speaker may be heard as well: it takes
		// more, and for longer, to count as the user talking over it.
		const speaking = A.peek($voice, 'speaking');
		const threshold = Math.max(MIN_LEVEL, floor * 3) * (speaking ? 2 : 1);
		if (!speech) {
			floor = level < floor ? level : floor + (level - floor) * frameMs / FLOOR_RISE_MS;
			before.push(data);
			if (before.length * frameMs > PREROLL_MS) before.shift();
			loud = level > threshold ? loud + frameMs : 0;
			if (loud < (speaking ? 250 : 60)) return;
			speech = before;
			before = [];
			quiet = 0;
			$voice.hearing = true;
			interrupt();
			return;
		}
		speech.push(data);
		if (level > threshold * 0.6) {
			quiet = 0;
			loud += frameMs;
			guess = undefined;
		} else quiet += frameMs;
		const words = loud >= MIN_SPEECH_MS;
		if (!guess && words && quiet >= GUESS_MS && speech.length * frameMs <= GUESS_MAX_MS) {
			const mine = guess = transcribe(speech);
			void mine.then(() => { if (guess === mine) end(mine); });
		}
		if (quiet < HANGOVER_MS && speech.length * frameMs < MAX_SEGMENT_MS) return;
		// A cough or a door is no words, and whatever it cut off goes on.
		end(guess ?? (words ? transcribe(speech) : Promise.resolve('')));
	};
	return {
		pid,
		close: () => {
			node.port.onmessage = null;
			guess = undefined;
			source.disconnect();
			stream.getTracks().forEach(track => track.stop());
			void audio?.suspend();
		},
	};
}

async function addFrames(ctx: AudioContext): Promise<void> {
	const url = URL.createObjectURL(new Blob([FRAMES], { type: 'text/javascript' }));
	try {
		await ctx.audioWorklet.addModule(url);
	} finally {
		URL.revokeObjectURL(url);
	}
}

/** What was said is heard in the order it was said in, however long each takes to transcribe. */
let transcripts: Promise<void> = Promise.resolve();

function heardIn(pid: string, text: Promise<unknown>): void {
	$voice.transcribing++;
	transcripts = transcripts.then(async () => {
		try {
			const said = await text;
			if (session?.pid === pid) await hear(pid, typeof said === 'string' ? said : '');
		} catch (e) {
			S.toast({ title: 'Voice', message: (e as Error).message, type: 'danger' });
		} finally {
			$voice.transcribing = Math.max(0, A.peek($voice, 'transcribing') - 1);
		}
	});
}

/** The words of a batch that send it, and that end the conversation. */
const BATCH_END = /(?:^|\s)(engage|exit)[\s.!?,]*$/i;

/**
 * What the user said, added to their batch, which it may end. Where it cut
 * off what the chief was saying, that goes on — unless there are words, in
 * which case the chief is told what of it was heard.
 */
async function hear(pid: string, text: string): Promise<void> {
	const cut = cutOff;
	cutOff = undefined;
	text = text.trim();
	if (cut && (!text || echoOf(text, cut.part.text))) {
		// More said meanwhile is for that to decide.
		if (A.peek($voice, 'hearing') || A.peek($voice, 'transcribing') > 1) cutOff ??= cut;
		else speak(cut.part, cut.voice, cut.at);
		return;
	}
	// Told before anything said after it, which it may change the meaning of (a yes, say).
	if (cut) await cmd('chiefCut', { pid, id: cut.part.id, heard: heardOf(cut) }).catch(() => undefined);
	if (!text) return;
	let batch = `${A.peek($drafts, pid) ?? ''} ${text}`.trim();
	const end = BATCH_END.exec(batch);
	if (!end) {
		$drafts[pid] = batch;
		return;
	}
	batch = batch.slice(0, end.index).trim();
	if (end[1].toLowerCase() === 'exit') {
		$drafts[pid] = batch;
		return stopVoice();
	}
	$drafts[pid] = '';
	if (!batch) return;
	sent();
	await cmd('chiefSay', { pid, text: batch });
}

/** Words that are mostly those of what was being said are the speaker's echo. */
function echoOf(text: string, spoken: string): boolean {
	const words = (s: string) => s.toLowerCase().match(/[\p{L}\p{N}']+/gu) ?? [];
	const heard = words(text);
	const said = new Set(words(spoken));
	return heard.length > 0 && heard.filter(w => said.has(w)).length >= heard.length * 0.7;
}

/** A recording as 16 kHz 16-bit mono WAV, which is plenty for speech. */
function wav(frames: Float32Array[], rate: number): ArrayBuffer {
	const samples = new Float32Array(frames.reduce((n, f) => n + f.length, 0));
	let offset = 0;
	for (const f of frames) {
		samples.set(f, offset);
		offset += f.length;
	}
	const step = rate / 16000;
	const n = Math.floor(samples.length / step);
	const buf = new ArrayBuffer(44 + n * 2);
	const view = new DataView(buf);
	const text = (at: number, s: string) => { for (let i = 0; i < s.length; i++) view.setUint8(at + i, s.charCodeAt(i)); };
	text(0, 'RIFF');
	view.setUint32(4, 36 + n * 2, true);
	text(8, 'WAVEfmt ');
	view.setUint32(16, 16, true);
	view.setUint16(20, 1, true); // PCM
	view.setUint16(22, 1, true); // mono
	view.setUint32(24, 16000, true);
	view.setUint32(28, 32000, true);
	view.setUint16(32, 2, true);
	view.setUint16(34, 16, true);
	text(36, 'data');
	view.setUint32(40, n * 2, true);
	// Each sample the average of those it stands for: a crude low-pass, which
	// keeps the higher pitches from folding back down as noise.
	for (let i = 0; i < n; i++) {
		const from = Math.floor(i * step);
		const to = Math.min(samples.length, Math.floor((i + 1) * step));
		let sum = 0;
		for (let j = from; j < to; j++) sum += samples[j];
		const s = sum / Math.max(1, to - from);
		view.setInt16(44 + i * 2, Math.max(-1, Math.min(1, s)) * 0x7fff, true);
	}
	return buf;
}

// --- speaking ---

type Part = { id: string; text: string };

/** The part being spoken: where in its voice it started, and when. */
let current: { part: Part; voice: AudioBuffer; from: number; started: number; source: AudioBufferSourceNode } | undefined;
/** The part the user started talking over, and where in its voice, until what they said is in. */
let cutOff: { part: Part; voice: AudioBuffer; at: number } | undefined;
/** The voice of the part first in line, asked for while it waits. */
let ahead: { id: string; voice: Promise<AudioBuffer> } | undefined;

/** The host has the chief's voice say the text. */
function voiceOf(pid: string, text: string): Promise<AudioBuffer> {
	const voice = send('speak', { pid, text })
		.then(data => fetch(`data:audio/mpeg;base64,${data}`))
		.then(response => response.arrayBuffer())
		.then(mp3 => audio!.decodeAudioData(mp3));
	voice.catch(() => undefined); // a failure is told where the voice is waited for
	return voice;
}

/** Take the next part the chief has to say from the daemon, and say it. */
async function speakNext(pid: string): Promise<void> {
	$voice.speaking = true; // what is taken is spoken: nothing else takes one meanwhile
	const next = ahead;
	const part = await cmd('chiefTake', { pid }).catch(() => false) as Part | false;
	let voice: AudioBuffer | undefined;
	try {
		if (part) voice = await (next?.id === part.id ? next.voice : voiceOf(pid, part.text));
	} catch (e) {
		// Rather than leave the chief talking to no one, the conversation ends,
		// and what it says goes into its log, as for anyone not in voice mode.
		if (session?.pid === pid) {
			S.toast({ title: 'Voice', message: `The chief could not be voiced (${(e as Error).message}), so the conversation ended: its replies are in its log.`, type: 'danger' });
			stopVoice();
		}
	}
	if (part && voice && session?.pid === pid && !A.peek($voice, 'hearing')) return speak(part, voice, 0);
	if (part && voice && session?.pid === pid) cutOff = { part, voice, at: 0 }; // the user started talking as it came
	$voice.speaking = false;
}

/** Say the part, from `from` seconds into its voice on. */
function speak(part: Part, voice: AudioBuffer, from: number): void {
	const source = audio!.createBufferSource();
	source.buffer = voice;
	source.connect(audio!.destination);
	const mine = { part, voice, from, started: audio!.currentTime, source };
	current = mine;
	$voice.speaking = true;
	source.onended = () => {
		if (current !== mine) return; // cut off
		current = undefined;
		$voice.speaking = false;
	};
	source.start(0, from);
}

/** The user started talking: what the chief was saying stops, to go on or be cut off (see hear). */
function interrupt(): void {
	if (!current) return;
	// Going on, it says again the word it was at.
	const at = Math.max(0, current.from + audio!.currentTime - current.started - 0.3);
	cutOff = { part: current.part, voice: current.voice, at };
	stopSpeaking();
}

function stopSpeaking(): void {
	current?.source.stop();
	current = undefined;
	$voice.speaking = false;
}

/** What was heard of a part cut off: its words up to as far into it as its voice got. */
function heardOf(cut: NonNullable<typeof cutOff>): string {
	const upTo = Math.round(cut.part.text.length * Math.min(1, cut.at / cut.voice.duration));
	return cut.part.text.slice(0, upTo).replace(/\S*$/, '');
}

// --- sounds ---

/** A short tone, fading out from `gain`, `delay` seconds from now. */
function beep(freq: number, delay: number, length: number, gain: number): void {
	if (!audio) return;
	const at = audio.currentTime + delay;
	const osc = audio.createOscillator();
	const amp = audio.createGain();
	osc.frequency.value = freq;
	amp.gain.setValueAtTime(gain, at);
	amp.gain.exponentialRampToValueAtTime(0.0001, at + length);
	osc.connect(amp).connect(audio.destination);
	osc.start(at);
	osc.stop(at + length);
}

/** The conversation is on: tick-tick, a little higher while the chief is thinking. */
function tick(thinking: boolean): void {
	const freq = thinking ? 2600 : 1900;
	beep(freq, 0, 0.025, 0.04);
	beep(freq, 0.14, 0.025, 0.04);
}

/** The chief has something to say, which waits for the user to send what they are saying. */
function ding(): void {
	beep(880, 0, 0.3, 0.12);
	beep(1320, 0.12, 0.35, 0.12);
}

/** What the user said is on its way to the chief: a short, low step up. */
function sent(): void {
	beep(440, 0, 0.12, 0.1);
	beep(554, 0.07, 0.2, 0.1);
}

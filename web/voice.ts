import A from 'aberdeen';
import * as S from 'staffa';
import { base64 } from './attach.ts';
import { $state, watch } from './conn.ts';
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
 * spoken yet, so the chief never says what is outdated first.
 *
 * Talking over it cuts it off; the chief is told what was heard of the part
 * (see chiefCut), unless what cut it off was no words at all, or the speaker's
 * own echo, which has it carry on where it was.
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
/** What came just before the speech was heard to start, which holds its first sound. */
const PREROLL_MS = 400;
/** Speech this long is transcribed without waiting for a pause. */
const MAX_SEGMENT_MS = 30_000;
/** Less loud sound than this in a stretch is a noise, not words. */
const MIN_SPEECH_MS = 250;
/** Loudness below this is never speech, however quiet the room. */
const MIN_LEVEL = 0.01;
const TICK_MS = 3000;

/** The voice conversation under way: the microphone and what listens to it. */
let session: { pid: string; close: () => void } | undefined;

/** Start talking with the project's chief, ending any conversation with another. */
export async function startVoice(pid: string): Promise<void> {
	stopVoice();
	speechSynthesis.speak(new SpeechSynthesisUtterance('')); // some browsers speak later only once a click has had them speak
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
		const unsaid: { id: string }[] = $state.projects[pid]?.chief?.unsaid ?? [];
		const fresh = unsaid.filter(part => !known.has(part.id));
		for (const part of fresh) known.add(part.id);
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

	// The room's loudness, followed down at once and up slowly, so that speech
	// does not count as the room.
	let floor = MIN_LEVEL / 3;
	let before: Float32Array[] = []; // the frames before speech started, as far back as PREROLL_MS
	let speech: Float32Array[] | undefined; // the stretch of speech being heard
	let loud = 0; // ms of loud sound: in a row before speech starts, in all within it
	let quiet = 0; // ms of quiet in a row, within speech
	const frameMs = 1024 / rate * 1000;
	node.port.onmessage = ({ data }: MessageEvent<Float32Array>) => {
		let sum = 0;
		for (const x of data) sum += x * x;
		const level = Math.sqrt(sum / data.length);
		// While the chief speaks, the speaker may be heard as well: it takes
		// more, and for longer, to count as the user talking over it.
		const speaking = A.peek($voice, 'speaking');
		const threshold = Math.max(MIN_LEVEL, floor * 3) * (speaking ? 2 : 1);
		if (!speech) {
			floor = level < floor ? level : floor + (level - floor) * 0.02;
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
		} else quiet += frameMs;
		if (quiet < HANGOVER_MS && speech.length * frameMs < MAX_SEGMENT_MS) return;
		const heard = speech;
		const words = loud >= MIN_SPEECH_MS;
		speech = undefined;
		loud = 0;
		$voice.hearing = false;
		// A cough or a door is no words, and whatever it cut off goes on.
		heardIn(pid, words ? cmd('transcribe', { pid, audio: base64(wav(heard, rate)), format: 'wav' }) : Promise.resolve(''));
	};
	return {
		pid,
		close: () => {
			node.port.onmessage = null;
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
		else speak(cut.part, cut.at);
		return;
	}
	// Told before anything said after it, which it may change the meaning of (a yes, say).
	if (cut) await cmd('chiefCut', { pid, id: cut.part.id, heard: cut.part.text.slice(0, cut.at) }).catch(() => undefined);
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
	if (batch) await cmd('chiefSay', { pid, text: batch });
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

/** The part being spoken, and how far it got: the start of the word it is at. */
let current: { part: Part; at: () => number; utterance: SpeechSynthesisUtterance } | undefined;
/** The part the user started talking over, until what they said is in. */
let cutOff: { part: Part; at: number } | undefined;

/** Take the next part the chief has to say from the daemon, and say it. */
async function speakNext(pid: string): Promise<void> {
	$voice.speaking = true; // what is taken is spoken: nothing else takes one meanwhile
	const part = await cmd('chiefTake', { pid }).catch(() => false) as Part | false;
	if (part && session?.pid === pid && !A.peek($voice, 'hearing')) return speak(part, 0);
	if (part && session?.pid === pid) cutOff = { part, at: 0 }; // the user started talking as it came
	$voice.speaking = false;
}

/** Say the part, from the character `from` on. */
function speak(part: Part, from: number): void {
	const utterance = new SpeechSynthesisUtterance(part.text.slice(from));
	const voice = pickVoice();
	if (voice) utterance.voice = voice;
	// Where the voice says which word it is at, that is how far it got; where
	// it does not, a guess from the time it took.
	const started = Date.now();
	let at = -1;
	utterance.onboundary = e => { at = from + e.charIndex; };
	const reached = () => Math.min(part.text.length, at >= 0 ? at : from + Math.round((Date.now() - started) / 1000 * 14));
	utterance.onend = utterance.onerror = () => {
		if (current?.utterance !== utterance) return;
		current = undefined;
		$voice.speaking = false;
	};
	current = { part, at: reached, utterance };
	$voice.speaking = true;
	speechSynthesis.speak(utterance);
}

/** The user started talking: what the chief was saying stops, to go on or be cut off (see hear). */
function interrupt(): void {
	if (!current) return;
	cutOff = { part: current.part, at: current.at() };
	stopSpeaking();
}

function stopSpeaking(): void {
	current = undefined;
	speechSynthesis.cancel();
	$voice.speaking = false;
}

/** A voice in the browser's language, the natural sounding ones first. */
function pickVoice(): SpeechSynthesisVoice | undefined {
	const lang = navigator.language.split('-')[0];
	const voices = speechSynthesis.getVoices().filter(v => v.lang.split(/[-_]/)[0] === lang);
	return voices.find(v => /natural|neural|enhanced|premium|google/i.test(v.name)) ?? voices.find(v => v.localService) ?? voices[0];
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

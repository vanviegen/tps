package daemon

import "errors"

// Dictation: the composer's microphone (see web/dictate.ts) records in the
// browser, and the daemon of the task's host has OpenRouter transcribe the
// recording. A management key can only manage keys, so the host makes a key
// of its own for this with it, without a limit, the first time it is needed:
// dictating takes no budget. The chief's voice (see web/voice.ts) comes from
// OpenRouter the same way.

const (
	dictationModel = "deepgram/nova-3"
	// Quick to answer (a sentence in about a third of a second), and in any of 32 languages.
	speechModel = "elevenlabs/eleven-flash-v2.5"
	speechVoice = "sarah"
)

// Transcribe turns a recording (base64, in a container format such as webm
// or mp4) into text.
func (m *Manager) Transcribe(audio, format string) (string, error) {
	key, err := m.dictationKey()
	if err != nil {
		return "", err
	}
	var out struct {
		Text string `json:"text"`
	}
	err = openRouterAPI(key, "POST", "/audio/transcriptions", map[string]any{
		"model":       dictationModel,
		"input_audio": map[string]string{"data": audio, "format": format},
	}, &out)
	return out.Text, err
}

// Speak says text, as MP3.
func (m *Manager) Speak(text string) ([]byte, error) {
	key, err := m.dictationKey()
	if err != nil {
		return nil, err
	}
	var mp3 []byte
	err = openRouterAPI(key, "POST", "/audio/speech", map[string]any{
		"model":           speechModel,
		"voice":           speechVoice,
		"input":           text,
		"response_format": "mp3",
	}, &mp3)
	return mp3, err
}

// dictationKey is the host's key for dictating, made the first time it is asked for.
func (m *Manager) dictationKey() (string, error) {
	m.dictMu.Lock()
	defer m.dictMu.Unlock()
	m.mu.Lock()
	mgmtKey, key := m.orKey, m.dictKey
	m.mu.Unlock()
	if key != "" {
		return key, nil
	}
	if mgmtKey == "" {
		return "", errors.New("Dictating needs an OpenRouter management key, which this host has none of: set one on the host's page")
	}
	var out struct {
		Key string `json:"key"`
	}
	if err := openRouterAPI(mgmtKey, "POST", "/keys", map[string]any{"name": "TPS dictation"}, &out); err != nil {
		return "", err
	}
	if out.Key == "" {
		return "", errors.New("OpenRouter answered without a key")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.orKey == mgmtKey { // not replaced meanwhile
		m.dictKey = out.Key
		m.saveL()
	}
	return out.Key, nil
}

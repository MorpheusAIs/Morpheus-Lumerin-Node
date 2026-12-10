import { normalizeModelTags } from '../../store/utils/modelMetadata';

export const isClosed = (item, now = Date.now()) => {
  if (!item || typeof item !== 'object') return true;

  const rawClosedAt = item.ClosedAt;
  const closedAt = Number(rawClosedAt ?? 0);
  const hasClosed = Number.isFinite(closedAt)
    ? closedAt > 0
    : Boolean(rawClosedAt);
  if (hasClosed) return true;

  const endsAt = Number(item.EndsAt) * 1000;
  return !Number.isFinite(endsAt) || endsAt <= now;
};

/** Notifies the Chat parent when its child countdown reaches zero. */
export const scheduleSessionExpiry = (item, onExpiry) => {
  if (typeof onExpiry !== 'function') return () => undefined;

  const now = Date.now();
  if (isClosed(item, now)) {
    onExpiry();
    return () => undefined;
  }

  const timeout = setTimeout(onExpiry, Number(item.EndsAt) * 1000 - now);
  return () => clearTimeout(timeout);
};

// On-chain tag that marks a model as running inside a Trusted Execution Environment (TEE).
// Mirrors the backend IsTeeModel() check in proxy-router/internal/blockchainapi/model_tags.go.
export const SECURE_TAG = 'tee';

export const isSecureModel = (model) =>
  normalizeModelTags(model?.Tags).some(
    (t) => t.toLowerCase().trim() === SECURE_TAG,
  );

// Plain-language copy explaining the TEE feature to non-technical users.
// Accuracy-checked against docs/concepts/tee-overview.mdx — do not over-claim.
export const SECURE_BADGE_TOOLTIP =
  'Secure: this model runs inside a Trusted Execution Environment (TEE) — hardware-isolated, encrypted memory. Your node verifies it before sending your prompts, and the provider cannot read them.';

export const SECURE_MODE_INFO =
  "Secure models run inside a Trusted Execution Environment (TEE). There are two kinds, and the chat header shows which one your session uses. SecretVM: your node verifies the provider's software at session open and on every prompt, confirming chat storage is off and prompts can't be logged. NEAR AI: the provider only passes on encrypted data. Your node verifies NEAR AI's TEE, encrypts every prompt for it and checks the signature of every answer. An answer whose signature could not be confirmed is marked unverified. None of this verifies the quality of the answer. Models without this label have no such guarantee.";

// The mode can be missing, for example if the session was opened on another
// device. Only NEAR AI signs replies, so a reply on record tells it as well.
export const isNearSession = (tee) =>
  tee?.teeMode === 'near-ohttp' || Boolean(tee?.lastReply);

export const secureBadgeLabel = (tee) => {
  if (isNearSession(tee)) {
    return ['Secure', 'NEAR AI', tee.servedModel].filter(Boolean).join(' · ');
  }
  return tee?.teeMode === 'secretvm' ? 'Secure · SecretVM' : 'Secure';
};

// Maps on-chain model tags to an interaction modality. Mirrors the backend
// DetectModelType() synonym lists in proxy-router/internal/blockchainapi/model_tags.go.
export const MODALITY_TAGS = {
  stt: ['stt', 'transcribe', 's2t', 'speech', 'speech-to-text', 'speech2text'],
  tts: ['tts', 'text-to-speech', 'text2speech', 't2s'],
  embedding: ['embedding', 'embeddings'],
  llm: ['llm', 'textgeneration', 'text2text', 'text-to-text', 't2t'],
  video: [
    'video',
    'text2video',
    'text-to-video',
    't2v',
    'image2video',
    'image-to-video',
    'i2v',
  ],
};

// Returns 'stt' | 'tts' | 'embedding' | 'video' | 'llm' for a model. LLM is the
// default when no recognised modality tag is present. Video is a fallback, as
// on the backend: a model that also carries a chat tag is served as chat.
export const getModelModality = (model) => {
  const declaredType = String(model?.ModelType ?? '')
    .trim()
    .toLowerCase();
  if (declaredType === 'stt' || declaredType === 'tts') return declaredType;
  if (declaredType === 'embedding' || declaredType === 'embeddings') {
    return 'embedding';
  }
  if (declaredType === 'llm' || declaredType === 'decisions') return 'llm';
  if (declaredType === 'video') return 'video';

  const tags = normalizeModelTags(model?.Tags).map((t) => t.toLowerCase());
  for (const k of ['stt', 'tts', 'embedding']) {
    if (tags.some((t) => MODALITY_TAGS[k].includes(t))) {
      return k;
    }
  }
  if (
    !tags.some((t) => MODALITY_TAGS.llm.includes(t)) &&
    tags.some((t) => MODALITY_TAGS.video.includes(t))
  ) {
    return 'video';
  }
  return 'llm';
};

// The marketplace currently publishes modality, not provider tool support.
// This predicate therefore identifies models that can be *tried* with Cowork;
// it must never be presented as verified native-tool compatibility.
export const isCoworkCandidate = (model) => {
  if (!model || model.isLocal || model.IsDeleted === true) return false;
  const type = String(model?.ModelType ?? '')
    .trim()
    .toLowerCase();
  const tags = normalizeModelTags(model?.Tags).map((tag) => tag.toLowerCase());
  if (type === 'llm') return true;
  if (type && type !== 'unknown') return false;
  if (tags.includes('llm') || tags.includes('chat')) return true;
  const nonChatTags = Object.values(MODALITY_TAGS)
    .flat()
    .filter((tag) => !MODALITY_TAGS.llm.includes(tag));
  return !nonChatTags.some((tag) => tags.includes(tag));
};

export const makeId = (length) => {
  let result = '';
  const characters =
    'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789';
  const charactersLength = characters.length;
  let counter = 0;
  while (counter < length) {
    result += characters.charAt(Math.floor(Math.random() * charactersLength));
    counter += 1;
  }
  return result;
};

export const generateHashId = (length = 64) => {
  const hex = [...Array(length)]
    .map(() => Math.floor(Math.random() * 16).toString(16))
    .join('');
  return `0x${hex}`;
};

export const getHashCode = (string) => {
  var hash = 0;
  for (var i = 0; i < string.length; i++) {
    var code = string.charCodeAt(i);
    hash = (hash << 5) - hash + code;
    hash = hash & hash; // Convert to 32bit integer
  }
  return Math.abs(hash);
};

const colors = [
  '#1899cb',
  '#da4d76',
  '#d66b38',
  '#d39d00',
  '#b46fc4',
  '#269c68',
  '#86858a',
];

export const getColor = (name) => {
  if (!name) {
    return;
  }
  return colors[(getHashCode(name) + 1) % colors.length];
};

export const tryParseDataChunk = (decodedChunk) => {
  const lines = decodedChunk.split('\n');
  const trimmedData = lines.map((line) => line.replace(/^data: /, ''));
  const filteredData = trimmedData.filter(
    (line) => !['', '[DONE]'].includes(line),
  );

  let isChunkIncomplete = false;
  const parsedData = filteredData.map((line) => {
    try {
      return JSON.parse(line);
    } catch (e) {
      console.warn('Failed to parse line');
      isChunkIncomplete = true;
      return null;
    }
  });

  return { data: parsedData, isChunkIncomplete };
};

export const formatSmallNumber = (number) => {
  const strNum = String(number);
  if (!strNum.includes('e')) {
    return number;
  }

  const exponentionalIndex = strNum.indexOf('-');
  if (exponentionalIndex == -1) {
    return number;
  }
  const pow = strNum.substring(exponentionalIndex + 1);
  return number.toFixed(+pow);
};

export const getTimeRemaining = (endtime) => {
  const total = endtime - Date.parse(new Date());
  const seconds = Math.floor((total / 1000) % 60);
  const minutes = Math.floor((total / 1000 / 60) % 60);
  const hours = Math.floor((total / (1000 * 60 * 60)) % 24);
  const days = Math.floor(total / (1000 * 60 * 60 * 24));

  return {
    days,
    hours,
    minutes,
    seconds,
  };
};

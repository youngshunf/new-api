export const meta = {
  apiVersion: 1,
  key: "kie-suno",
  name: "Suno (Kie.ai)",
  icon: "Suno",
  description: {
    en: "Suno music generation through Kie.ai (instrumentals and songs from lyrics)",
    zh: "经 Kie.ai 调用 Suno 生成音乐（纯音乐与按歌词成歌）",
  },
  version: "1.0.0",
  author: { name: "Astra" },
  baseUrl: "https://api.kie.ai",
  models: ["suno-v6"],
  fetchMode: "per_task",
  // Kie.ai 没有幂等键，重提就是第二笔订单。
  replaySafeSubmit: false,
  usageSchema: {
    // 一次建单固定计一次（含两首候选），与时长、首数无关。
    generations: {
      type: "number",
      unit: "count",
      unitLabel: { en: "generation", zh: "次" },
      description: { en: "Music generation unit price", zh: "音乐生成单价" },
    },
  },
  protocols: [{ name: "openai_responses", supports: ["stream", "sync", "background"] }],
  // 音乐插件共用这一条路由与应答形状，换厂商只换渠道。
  routes: [{ method: "POST", path: "/v1/music/generations", type: "submit", decode: "submitMusic", render: "musicSubmitted" }],
};

const MODEL = "suno-v6";
const MODES = ["text_to_instrumental", "lyrics_to_song"];
// 厂商一次给两首，节点的产物键不收 "~" 等字符。
const ARTIFACT_KEYS = ["audio-1", "audio-2"];

function trimmed(value) {
  return String(value || "").trim();
}

function jsonBody(ctx) {
  if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
  const body = ctx.body.value;
  if (!body || typeof body !== "object" || Array.isArray(body)) throw new Error("request body must be an object");
  return body;
}

// 建单字段的唯一校验。原生路由经 decoder 用它；通用入口 POST /v1/tasks/{key} 把原始请求体
// 直接交给 buildSubmitRequest。宿主在预扣费之前调用两者，抛错即零扣费。
function musicRequest(body) {
  if (!MODES.includes(body.mode)) throw new Error("mode must be text_to_instrumental or lyrics_to_song");
  const prompt = typeof body.prompt === "string" ? body.prompt.trim() : "";
  if (!prompt) throw new Error("prompt is required");
  const request = { mode: body.mode, prompt: prompt };
  // 不支持的组合明确拒绝，不悄悄丢掉歌词。
  if (body.mode === "lyrics_to_song") {
    if (!trimmed(body.lyrics)) throw new Error("lyrics is required for lyrics_to_song");
    request.lyrics = String(body.lyrics);
  } else if (body.lyrics !== undefined && body.lyrics !== null) {
    throw new Error("lyrics is only allowed for lyrics_to_song");
  }
  // 厂商 V6 只收 10 到 360 秒。放到厂商侧才拒的话任务已经建了，节点还会当成描述或歌词有问题。
  const seconds = body.duration_seconds;
  if (seconds !== undefined && seconds !== null) {
    if (!Number.isInteger(seconds) || seconds < 10 || seconds > 360) {
      throw new Error("duration_seconds must be an integer from 10 to 360");
    }
    request.duration_seconds = seconds;
  }
  return request;
}

export function buildSubmitRequest(ctx) {
  const request = musicRequest(ctx.requestBody || {});
  const song = request.mode === "lyrics_to_song";
  const input = {
    // 非自定义模式不收时长，恒用自定义模式。
    custom_mode: true,
    instrumental: !song,
    model: "V6",
    // 取描述前 80 个字符作标题；按码点截，不切坏代理对。
    title: Array.from(request.prompt).slice(0, 80).join(""),
    style: request.prompt,
  };
  if (song) input.lyrics = request.lyrics;
  if (request.duration_seconds !== undefined) input.duration = request.duration_seconds;
  return {
    url: ctx.baseUrl + "/api/v1/jobs/createTask",
    method: "POST",
    headers: { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json" },
    body: { model: "ai-music-api/generate", input: input },
  };
}

// 厂商业务错误的 msg 讲的是平台与厂商之间的账户（密钥、余额、限流），而失败原因会展示给
// 调用方，容易读成他自己的余额或权限问题：固定成一句，只留错误码。
function providerUnavailable(code) {
  return "music provider is unavailable" + (Number.isInteger(code) ? " (vendor code " + code + ")" : "");
}

export function parseSubmitResponse(ctx, resp) {
  const body = resp.body && typeof resp.body === "object" ? resp.body : {};
  const taskId = trimmed(body.data && body.data.taskId);
  if (body.code === 200 && taskId) return { taskId: taskId };
  // 业务错误也是 HTTP 200。返回 immediate 失败：不计费、不轮询、不换渠道。
  // taskId 不能省，宿主对空 taskId 一律判应答无效。
  let reason;
  if (body.code === 200) reason = "music generation returned no task id";
  // 只有输入错误带厂商原文，调用方要据此改歌词或描述。
  else if (body.code === 422) reason = "input_rejected: " + (trimmed(body.msg) || "the request was rejected");
  else reason = providerUnavailable(body.code);
  return { taskId: ctx.publicTaskId, immediate: { status: "FAILURE", reason: reason } };
}

export function buildQueryRequest(ctx) {
  return {
    url: ctx.baseUrl + "/api/v1/jobs/recordInfo?taskId=" + encodeURIComponent(ctx.taskId),
    method: "GET",
    headers: { Authorization: "Bearer " + ctx.apiKey },
  };
}

// 曲目取自 data.response.data；缺 response 时解析字符串 data.resultJson。
function audioURLs(body) {
  const record = (body && body.data) || {};
  let result = record.response;
  if (!result && typeof record.resultJson === "string") {
    try {
      result = JSON.parse(record.resultJson);
    } catch (error) {
      result = null;
    }
  }
  const tracks = result && Array.isArray(result.data) ? result.data : [];
  return tracks
    .map(function (track) {
      return trimmed(track && track.audio_url);
    })
    .filter(Boolean)
    .slice(0, ARTIFACT_KEYS.length);
}

export function parseTaskResult(ctx, body) {
  const record = (body && body.code === 200 && body.data) || {};
  switch (record.state) {
    case "waiting":
    case "queuing":
      return { status: "QUEUED" };
    case "generating":
      return { status: "IN_PROGRESS" };
    case "success":
      // 没拿到东西不能收费：记 UNKNOWN，连续多次后由宿主判失败退款。
      if (!audioURLs(body).length) return { status: "UNKNOWN", reason: "success without audio_url" };
      return { status: "SUCCESS" };
    case "fail": {
      const reason = trimmed(record.failMsg) || "music generation failed";
      return { status: "FAILURE", reason: String(record.failCode) === "400" ? "input_rejected: " + reason : reason };
    }
    default:
      if (body && body.code === 200) return { status: "UNKNOWN", reason: "unrecognized task state" };
      return { status: "UNKNOWN", reason: providerUnavailable(body && body.code) };
  }
}

export function listArtifacts(task) {
  if (task.status !== "SUCCESS") return [];
  return audioURLs(task.data).map(function (url, index) {
    return { key: ARTIFACT_KEYS[index], type: "audio", mimeType: "audio/mpeg" };
  });
}

export function buildContentRequest(ctx) {
  const url = audioURLs(ctx.data)[ARTIFACT_KEYS.indexOf(ctx.artifactKey)];
  if (!url) throw new Error("artifact_not_found");
  // 音频在另一个域名且公开可读：不带渠道密钥。预签名链接拒 HEAD，固定用 GET。
  return { url: url, method: "GET", credentialless: true };
}

export function extractUsage(ctx) {
  // 返回倍率会让按次价格再乘一遍。
  if (ctx.usagePurpose === "billing_ratios") return null;
  return { generations: 1 };
}

export function extractUsageOnComplete() {
  return { generations: 1 };
}

function submitMusic(ctx) {
  const body = jsonBody(ctx);
  // 模型归属由宿主按 meta.models 与渠道别名核对；这里按名字判断会拒掉别名。
  const model = trimmed(body.model);
  if (!model) throw new Error("model is required");
  return { kind: "submit", model: model, requestBody: Object.assign({ model: model }, musicRequest(body)) };
}

// 厂商答非 2xx 时 error.message 是它的原始正文。密钥、欠费、资源包用尽是平台与厂商之间的事，
// 不能让调用方以为是自己的权限或余额问题。
function isVendorAccountError(error) {
  // 路由准备之后网关自己不发 401、402。
  if (error.httpStatus === 401 || error.httpStatus === 402) return true;
  // 网关自己的 403 要么带保留的错误码（额度），要么是一句说明（无模型权限、分组不可用）；
  // 厂商正文是 JSON 或错误页，正文为空时是宿主的缺省句。
  const message = String(error.message || "");
  return error.httpStatus === 403 && error.code === "permission_denied" && (/^\s*[{<]/.test(message) || message === "Access denied");
}

export const native = {
  submitMusic: submitMusic,
  musicSubmitted: function (ctx, task) {
    return { task_id: task.task_id, status: "queued" };
  },
  error: function (ctx, error) {
    if (isVendorAccountError(error)) {
      return { __status: 503, __body: { error: { code: "upstream_unavailable", message: "music provider is unavailable" } } };
    }
    return { error: { code: error.code, message: error.message } };
  },
};

function responsesText(input) {
  if (typeof input === "string") return input.trim();
  const texts = [];
  for (const item of Array.isArray(input) ? input : []) {
    if (typeof item === "string") {
      texts.push(item);
      continue;
    }
    if (!item || typeof item !== "object") continue;
    const content = item.content === undefined ? [item] : [].concat(item.content);
    for (const part of content) {
      if (typeof part === "string") texts.push(part);
      else if (part && ["input_text", "text"].includes(part.type) && typeof part.text === "string") texts.push(part.text);
    }
  }
  return texts.join("\n").trim();
}

function audioPlayers(ctx) {
  const players = [];
  for (const key of ARTIFACT_KEYS) {
    const artifact = ctx && ctx.artifacts && ctx.artifacts[key];
    const url = trimmed(artifact && artifact.url);
    if (!url) continue;
    const escaped = url.replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
    players.push('<audio controls src="' + escaped + '"></audio>');
  }
  if (!players.length) throw new Error("audio artifact is unavailable");
  return players.join("\n");
}

export const protocols = {
  openai_responses: {
    decodeRequest: function (ctx) {
      const req = jsonBody(ctx);
      if (trimmed(ctx.upstreamModel || ctx.model) !== MODEL) throw new Error("model must be " + MODEL);
      // 本协议没有结构化参数：input 文本一律按纯音乐描述处理。
      const prompt = responsesText(req.input);
      if (!prompt) throw new Error("input is required");
      return { kind: "submit", model: ctx.model, requestBody: { model: ctx.model, mode: "text_to_instrumental", prompt: prompt } };
    },
    renderEvents: function (ctx, task, previousState) {
      const status = String(task.status || "UNKNOWN").toUpperCase();
      const value = Number(String(task.progress || "").replace("%", ""));
      const progress = Number.isFinite(value) && value >= 0 && value <= 100 && task.progress ? value : null;
      const state = { status: status, progress: progress };
      const repeated = previousState && previousState.status === status;
      if (status === "SUCCESS") return { events: repeated ? [] : [{ type: "output", data: audioPlayers(ctx) }], state: state, done: true };
      if (status === "FAILURE")
        return { events: [{ type: "error", code: "task_failed", message: task.fail_reason || "task failed" }], state: state, done: true };
      if (repeated && previousState.progress === progress) return { events: [], state: state, done: false };
      const event = { type: "progress", message: status.toLowerCase() };
      if (progress !== null) event.progress = progress;
      return { events: [event], state: state, done: false };
    },
    renderFinal: function (ctx) {
      return {
        output: [
          {
            type: "message",
            status: "completed",
            role: "assistant",
            content: [{ type: "output_text", text: audioPlayers(ctx), annotations: [], logprobs: [] }],
          },
        ],
        metadata: { vendor: "kie-suno" },
      };
    },
  },
};

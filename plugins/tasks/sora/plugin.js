export const meta = {
  apiVersion: 1,
  key: "sora",
  name: "Sora",
  icon: "Sora.Color",
  description: {
    en: "OpenAI Sora video generation (text-to-video, image-to-video, and remix)",
    zh: "OpenAI Sora 视频生成（文生视频、图生视频、remix）",
  },
  version: "1.1.10",
  channelTypes: [55, 1], // OpenAI-type channels natively serve sora with the same wire format
  author: { name: "QuantumNous" },
  models: ["sora-2", "sora-2-pro"],
  fetchMode: "per_task",
  // A New API gateway serves /v1/videos as a host protocol, so no URL changes.
  upstreams: ["vendor", "new_api"],
  usageSchema: {
    // Requested video duration in seconds.
    seconds: {
      type: "number",
      unit: "second",
      description: { en: "Video generation unit price", zh: "视频生成单价" },
    },
    // Requested output video dimensions. agnes also accepts the square sizes (rewritten to a 1:1 aspect ratio)
    // and, on agnes-video-2.5 only, the 1080P sizes (rewritten to the 1080P tier).
    size: {
      enum: ["720x1280", "1280x720", "1792x1024", "1024x1792", "1024x1024", "960x960", "1080x1920", "1920x1080"],
      enumLabels: {
        "720x1280": { en: "720x1280", zh: "720x1280" },
        "1280x720": { en: "1280x720", zh: "1280x720" },
        "1080x1920": { en: "1080x1920", zh: "1080x1920" },
        "1920x1080": { en: "1920x1080", zh: "1920x1080" },
        "1792x1024": { en: "1792x1024", zh: "1792x1024" },
        "1024x1792": { en: "1024x1792", zh: "1024x1792" },
        "1024x1024": { en: "1024x1024", zh: "1024x1024" },
        "960x960": { en: "960x960", zh: "960x960" },
      },
      description: { en: "Output video dimensions", zh: "输出视频尺寸" },
    },
  },
  protocols: [{ name: "openai_responses", supports: ["stream", "sync", "background"] }, "openai_video"],
};

function trimmed(value) {
  return String(value || "").trim();
}

function responsesInput(req) {
  const texts = [],
    images = [];
  const input = req.input;
  if (typeof input === "string") texts.push(input);
  else if (Array.isArray(input)) {
    for (const item of input) {
      if (typeof item === "string") {
        texts.push(item);
        continue;
      }
      if (!item || typeof item !== "object" || Array.isArray(item)) continue;
      const content = item.content === undefined ? [item] : Array.isArray(item.content) ? item.content : [item.content];
      for (const part of content) {
        if (typeof part === "string") {
          texts.push(part);
          continue;
        }
        if (!part || typeof part !== "object" || Array.isArray(part)) continue;
        if (["input_text", "text"].includes(part.type) && typeof part.text === "string") texts.push(part.text);
        if (["input_image", "image_url"].includes(part.type)) {
          let image = part.image_url;
          if (image && typeof image === "object") image = image.url;
          if (trimmed(image)) images.push(trimmed(image));
        }
      }
    }
  }
  return {
    prompt: texts
      .filter(function (text) {
        return trimmed(text);
      })
      .join("\n"),
    images: images,
  };
}

function responsesVideoText(ctx) {
  const artifact = ctx && ctx.artifacts && ctx.artifacts.video;
  const url = trimmed(artifact && artifact.url);
  if (!url) throw new Error("video artifact is unavailable");
  const escaped = url.replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
  return '<video controls src="' + escaped + '"></video>';
}

// agnes 视频模型族（上游模型名前缀，供应商文档的产品族事实）走 Sora 方言的 /v1/videos，但请求体有三处不同：
// `mode` 必填（纯文生 `text`；带首帧时 `keyframe`，首帧走 `first_frame`，只收公网 URL、不收 multipart 文件）、`seconds` 只收字符串、
// `size` 只收 `720P` 等档位而不收像素尺寸（画幅另由 `aspect_ratio` 表达）。真 Sora 与 New API 网关上游不受影响。
const AGNES_VIDEO_PREFIX = "agnes-video";
const AGNES_BILLED_DEFAULT_SECONDS = 4;
const AGNES_ASPECT_BY_SIZE = {
  "1280x720": "16:9",
  "720x1280": "9:16",
  "1792x1024": "16:9",
  "1024x1792": "9:16",
  "1024x1024": "1:1",
  "960x960": "1:1",
  "1920x1080": "16:9",
  "1080x1920": "9:16",
};
// 1080P 像素尺寸要发 `size: "1080P"` 档位（agnes-video-2.5 文档：720P/1080P/1K/2K，像素串被拒）；其余像素尺寸不发档位，沿用上游缺省。
// agnes-video-2.5-flash 文档只收 720P（其它值 400 `size must be 720P`），1080P 在建单前拒绝。
const AGNES_TIER_BY_SIZE = { "1920x1080": "1080P", "1080x1920": "1080P" };
const AGNES_720P_ONLY_PREFIX = "agnes-video-2.5-flash";

// agnes 参考模式（文档 reference）：参考图最多 8 张、参考音频最多 3 段；素材只收公网可读地址。
// 音频合计时长（2–12 秒）适配器看不到，交上游判；这里不截断、不转码，超出个数在建单前拒绝。
const AGNES_REFERENCE_MAX_IMAGES = 8;
const AGNES_REFERENCE_MAX_AUDIOS = 3;
const AGNES_REFERENCE_FORBIDDEN_FIELDS = ["first_frame", "last_frame", "input_reference", "image"];

function isAgnesVideo(ctx, model) {
  if (ctx.upstream && ctx.upstream.kind === "new_api") return false;
  return String(model || "").toLowerCase().startsWith(AGNES_VIDEO_PREFIX);
}

// 宿主规范参考图生视频（generation_mode=reference_to_video）：参考图进 images[]、参考音频进 audios[]，
// 保持客户端顺序（顺序即提示词里 <Picture N> / <Audio N> 的编号）。提示词原样透传，不替分身编写角色与音频的对应话术
// （agnes 文档没有把音频绑到角色的机制）。agnes 没有 generate_audio 开关，该字段在所有模式都不上送（agnesValues 统一丢弃）。
function agnesReferenceURLs(values, name, min, max) {
  const list = values[name];
  if (list === undefined && min === 0) return [];
  if (!Array.isArray(list) || list.length < min || list.length > max) {
    throw new Error("agnes video " + name + " must contain " + (min === 0 ? "at most " + max : min + " to " + max) + " URLs");
  }
  return list.map(function (url, index) {
    if (typeof url !== "string" || !/^https?:\/\/\S+$/i.test(url.trim())) throw new Error("agnes video " + name + "[" + index + "] must be an http(s) URL");
    return url.trim();
  });
}

function agnesReferenceValues(values) {
  if (values.generation_mode !== "reference_to_video") throw new Error("agnes video does not support generation_mode " + values.generation_mode);
  for (const key of AGNES_REFERENCE_FORBIDDEN_FIELDS) {
    if (values[key] !== undefined) throw new Error("agnes video reference_to_video cannot be combined with " + key);
  }
  const images = agnesReferenceURLs(values, "reference_images", 1, AGNES_REFERENCE_MAX_IMAGES);
  const audios = agnesReferenceURLs(values, "reference_audios", 0, AGNES_REFERENCE_MAX_AUDIOS);
  delete values.generation_mode;
  delete values.reference_images;
  delete values.reference_audios;
  values.mode = "reference";
  values.images = images;
  if (audios.length) values.audios = audios;
}

function agnesValues(values, hasFiles, model) {
  if (hasFiles) throw new Error("agnes video takes image URLs, not uploaded files");
  // agnes 没有声音开关（成片恒带音轨），上游拒收 generate_audio；各模式统一不上送。
  delete values.generate_audio;
  const firstFrame = values.input_reference || values.image;
  if (values.generation_mode !== undefined) {
    agnesReferenceValues(values);
  } else if (!firstFrame) {
    if (values.mode === undefined) values.mode = "text";
  } else {
    if (typeof firstFrame !== "string" || !/^https?:\/\//i.test(firstFrame)) throw new Error("agnes video first frame must be an http(s) URL");
    if (values.mode !== undefined && values.mode !== "keyframe") throw new Error("agnes video first frame requires keyframe mode");
    values.mode = "keyframe";
    values.first_frame = firstFrame;
    delete values.input_reference;
    delete values.image;
  }
  // multipart 建单经宿主归一后会另带 `duration`，并把未知字段拼成 `metadata`；agnes 拒收一切多余字段。
  if (values.seconds === undefined) values.seconds = values.duration;
  delete values.duration;
  delete values.metadata;
  // 计费按 extractUsage 的请求时长（缺省 4 秒）预扣；agnes 自身缺省 5 秒，缺省时显式发送计费时长，出片与计费一致。
  values.seconds = String(values.seconds === undefined ? AGNES_BILLED_DEFAULT_SECONDS : values.seconds);
  const size = trimmed(values.size);
  if (size && /^\d+x\d+$/.test(size)) {
    const aspect = AGNES_ASPECT_BY_SIZE[size];
    if (!aspect) throw new Error("agnes video does not support size " + size);
    const tier = AGNES_TIER_BY_SIZE[size];
    if (tier && String(model || "").toLowerCase().startsWith(AGNES_720P_ONLY_PREFIX)) {
      throw new Error("agnes-video-2.5-flash only supports 720P, not size " + size);
    }
    // keyframe 模式画幅跟随首帧图，上游拒收 aspect_ratio。
    if (values.aspect_ratio === undefined && values.mode !== "keyframe") values.aspect_ratio = aspect;
    if (tier) values.size = tier;
    else delete values.size;
  }
  return values;
}

function requestValues(req, model) {
  const values = Object.assign({}, req || {});
  values.model = model;
  return values;
}

export function buildSubmitRequest(ctx) {
  const req = ctx.requestBody || {};
  if (!String(req.prompt || "").trim()) throw new Error("field prompt is required");
  const action = ctx.action === "remix" ? "remix" : ctx.action;
  const headers = { Authorization: "Bearer " + ctx.apiKey };
  if (action === "remix") {
    headers["Content-Type"] = "application/json";
    return { url: ctx.baseUrl + "/v1/videos/" + ctx.originTaskId + "/remix", method: "POST", headers, body: requestValues(req, ctx.upstreamModel), action };
  }
  if (isAgnesVideo(ctx, ctx.upstreamModel)) {
    headers["Content-Type"] = "application/json";
    return { url: ctx.baseUrl + "/v1/videos", method: "POST", headers, body: agnesValues(requestValues(req, ctx.upstreamModel), (ctx.files || []).length > 0, ctx.upstreamModel) };
  }
  if ((ctx.files || []).length) {
    const parts = [];
    const values = requestValues(req, ctx.upstreamModel);
    for (const key of Object.keys(values)) {
      if (values[key] !== undefined && values[key] !== null && typeof values[key] !== "object") parts.push({ name: key, value: values[key] });
    }
    if (values.metadata && typeof values.metadata === "object" && !Array.isArray(values.metadata)) {
      parts.push({ name: "metadata", value: JSON.stringify(values.metadata) });
    }
    for (const file of ctx.files) parts.push({ name: file.field, fileRef: file.ref, filename: file.filename });
    return { url: ctx.baseUrl + "/v1/videos", method: "POST", headers, bodyType: "multipart", parts };
  }
  headers["Content-Type"] = "application/json";
  return { url: ctx.baseUrl + "/v1/videos", method: "POST", headers, body: requestValues(req, ctx.upstreamModel) };
}

export function parseSubmitResponse(ctx, resp) {
  const body = resp.body || {};
  const taskId = body.id || body.task_id;
  if (!taskId) throw new Error("task_id is empty");
  return { taskId, taskData: body };
}

export function extractUsage(ctx) {
  if (ctx.action === "remix") return {};
  const req = ctx.requestBody || {};
  let seconds = Number(req.seconds || req.duration || 4);
  if (!Number.isFinite(seconds) || seconds <= 0) seconds = 4;
  return { seconds: Math.min(seconds, 3600), size: req.size || "720x1280" };
}

export function extractUsageOnComplete(task, taskResult, body) {
  const facts = {};
  const seconds = Number((body || {}).seconds || (body || {}).duration || 0);
  if (Number.isFinite(seconds) && seconds > 0) facts.seconds = Math.min(seconds, 3600);
  const size = trimmed((body || {}).size);
  if (meta.usageSchema.size.enum.includes(size)) facts.size = size;
  return facts;
}

export function buildQueryRequest(ctx) {
  return { url: ctx.baseUrl + "/v1/videos/" + ctx.taskId, method: "GET", headers: { Authorization: "Bearer " + ctx.apiKey } };
}

export function parseTaskResult(ctx, body) {
  const statuses = {
    queued: "QUEUED",
    pending: "QUEUED",
    processing: "IN_PROGRESS",
    in_progress: "IN_PROGRESS",
    completed: "SUCCESS",
    failed: "FAILURE",
    cancelled: "FAILURE",
  };
  const mapped = statuses[body.status];
  const result = { status: mapped || "UNKNOWN" };
  if (!mapped) result.reason = "unrecognized status: " + String(body.status || "");
  if (body.progress > 0 && body.progress < 100) result.progress = body.progress + "%";
  if (result.status === "FAILURE") result.reason = body.error && body.error.message ? body.error.message : "task failed";
  return result;
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" ? [{ key: "video", type: "video" }] : [];
}

// agnes 走 Sora 方言却不实现 /v1/videos/{id}/content：其查询快照只给 video_id、不给 url，
// 出片地址要按 video_id 问自家端点 GET {base}/agnesapi?video_id=<id>，响应顶层 url 即出片。
// keyframe/reference 任务按 video_id 查询还必须带 model_name（纯文生带上同样可用），取快照里的上游模型名。
// 快照已带 url 就直接用。真 Sora 不返回 video_id；New API 网关上游由它自己的 sora 插件取片。两者都仍走 /content。
function agnesVideoURL(ctx) {
  const data = ctx.data && typeof ctx.data === "object" && !Array.isArray(ctx.data) ? ctx.data : {};
  const videoID = trimmed(data.video_id);
  if (!videoID || (ctx.upstream && ctx.upstream.kind === "new_api")) return "";
  let url = trimmed(data.url);
  if (!url) {
    const model = trimmed(data.model);
    const response = utils.fetch({
      url: ctx.baseUrl + "/agnesapi?video_id=" + encodeURIComponent(videoID) + (model ? "&model_name=" + encodeURIComponent(model) : ""),
      headers: { Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    });
    if (response.status !== 200 || !response.body || typeof response.body !== "object") {
      throw new Error("agnes video lookup failed: HTTP " + response.status);
    }
    url = trimmed(response.body.url);
  }
  if (!/^https?:\/\//i.test(url)) throw new Error("artifact_not_found");
  return url;
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  const agnesURL = agnesVideoURL(ctx);
  // 出片地址可能是只签了 GET 的对象存储链接；HEAD 客户端同样发 GET，宿主只回响应头。
  if (agnesURL) return { url: agnesURL, method: "GET", credentialless: true };
  return {
    url: ctx.baseUrl + "/v1/videos/" + encodeURIComponent(ctx.upstreamTaskId) + "/content",
    method: ctx.clientRequest.method,
    headers: { Authorization: "Bearer " + ctx.apiKey },
  };
}

export const protocols = {
  openai_responses: {
    decodeRequest: function (ctx) {
      if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
      const req = ctx.body.value;
      if (!req || typeof req !== "object" || Array.isArray(req)) throw new Error("request body must be an object");
      const model = trimmed(req.model);
      if (!model) throw new Error("model is required");
      if (req.input !== undefined && typeof req.input !== "string" && !Array.isArray(req.input)) throw new Error("input must be a string or array");
      if (req.images !== undefined && !Array.isArray(req.images)) throw new Error("images must be an array");
      if (req.metadata !== undefined && (!req.metadata || typeof req.metadata !== "object" || Array.isArray(req.metadata)))
        throw new Error("metadata must be an object");
      const input = responsesInput(req);
      const prompt = input.prompt || trimmed(req.prompt);
      if (!prompt) throw new Error("input is required");
      const images = [];
      for (const image of [req.image, req.input_reference].concat(req.images || [], input.images)) {
        if (trimmed(image) && !images.includes(trimmed(image))) images.push(trimmed(image));
      }
      const requestBody = { model: model, prompt: prompt };
      if (images.length) requestBody.input_reference = images[0];
      if (Object.prototype.hasOwnProperty.call(req, "seconds")) requestBody.seconds = req.seconds;
      else if (Object.prototype.hasOwnProperty.call(req, "duration")) requestBody.seconds = req.duration;
      if (Object.prototype.hasOwnProperty.call(req, "size")) requestBody.size = req.size;
      if (Object.prototype.hasOwnProperty.call(req, "metadata")) requestBody.metadata = req.metadata;
      return { kind: "submit", model: model, action: images.length ? "image_to_video" : "text_to_video", requestBody: requestBody };
    },
    renderEvents: function (ctx, task, previousState) {
      const status = String(task.status || "UNKNOWN").toUpperCase();
      const value = Number(String(task.progress || "").replace("%", ""));
      const progress = Number.isFinite(value) && value >= 0 && value <= 100 ? value : null;
      const state = { status: status, progress: progress };
      if (status === "SUCCESS") {
        const text = responsesVideoText(ctx);
        const events = previousState && previousState.status === status ? [] : [{ type: "output", data: text }];
        return { events: events, state: state, done: true };
      }
      if (status === "FAILURE")
        return { events: [{ type: "error", code: "task_failed", message: task.fail_reason || "task failed" }], state: state, done: true };
      if (previousState && previousState.status === status && previousState.progress === progress) return { events: [], state: state, done: false };
      const event = { type: "progress", message: status.toLowerCase() };
      if (progress !== null) event.progress = progress;
      return { events: [event], state: state, done: false };
    },
    renderFinal: function (ctx, _task) {
      return {
        output: [
          {
            type: "message",
            status: "completed",
            role: "assistant",
            content: [{ type: "output_text", text: responsesVideoText(ctx), annotations: [], logprobs: [] }],
          },
        ],
        metadata: { vendor: "sora" },
      };
    },
  },
};

const legacyRenderers = {
  openai_video: function (task) {
    const statuses = { NOT_START: "queued", SUBMITTED: "queued", QUEUED: "queued", IN_PROGRESS: "in_progress", SUCCESS: "completed", FAILURE: "failed" };
    const output = {
      id: task.task_id,
      object: "video",
      model: (task.properties || {}).origin_model_name || "",
      status: statuses[task.status] || "unknown",
      progress: Number(String(task.progress || "0").replace("%", "")),
      created_at: Number(task.created_at || 0),
    };
    const completedAt = Number(task.finished_at || task.updated_at || 0);
    if (completedAt > 0) output.completed_at = completedAt;
    if (task.status === "FAILURE") {
      output.error = { code: "video_generation_failed", message: "The video generation task failed." };
    }
    return output;
  },
};

protocols.openai_video = {
  decodeRequest: function (ctx) {
    if (!ctx.body || (ctx.body.kind !== "json" && ctx.body.kind !== "multipart")) throw new Error("JSON or multipart body required");
    if (ctx.body.kind === "json") {
      if (!ctx.body.value || Array.isArray(ctx.body.value)) throw new Error("JSON object required");
      const req = ctx.body.value;
      const seconds = req.seconds === undefined ? req.duration : req.seconds;
      if (seconds !== undefined && (!Number.isFinite(Number(seconds)) || Number(seconds) <= 0 || Number(seconds) > 3600))
        throw new Error("seconds must be between 1 and 3600");
      return {
        kind: "submit",
        model: ctx.model,
        action: req.generation_mode === "reference_to_video" ? "reference_to_video" : req.input_reference || req.image ? "image_to_video" : "text_to_video",
        requestBody: Object.assign({}, req, { model: ctx.model }),
      };
    }
    const first = function (name) {
      const values = (ctx.body.fields || {})[name] || [];
      if (values.length > 1) throw new Error(name + " must be provided once");
      return values[0];
    };
    const req = {};
    const fields = ctx.body.fields || {};
    for (const name of Object.keys(fields)) {
      req[name] = first(name);
    }
    let hasInputReferenceFile = false;
    for (const file of ctx.body.files || []) {
      if (file.field !== "input_reference") throw new Error("unexpected file field: " + file.field);
      if (hasInputReferenceFile) throw new Error("input_reference must be provided once");
      hasInputReferenceFile = true;
    }
    if (req.metadata !== undefined) {
      let parsed;
      try {
        parsed = JSON.parse(req.metadata);
      } catch (e) {
        throw new Error("metadata must be a JSON object string");
      }
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) throw new Error("metadata must be a JSON object string");
      req.metadata = parsed;
    }
    if (req.seconds !== undefined) req.seconds = Number(req.seconds);
    else if (req.duration !== undefined) req.seconds = Number(req.duration);
    const seconds = req.seconds === undefined ? req.duration : req.seconds;
    if (seconds !== undefined && (!Number.isFinite(Number(seconds)) || Number(seconds) <= 0 || Number(seconds) > 3600))
      throw new Error("seconds must be between 1 and 3600");
    return {
      kind: "submit",
      model: ctx.model,
      action: hasInputReferenceFile || req.input_reference || req.image ? "image_to_video" : "text_to_video",
      requestBody: Object.assign({}, req, { model: ctx.model }),
    };
  },
  render: function (ctx, task) {
    if (task.data && typeof task.data === "object" && !Array.isArray(task.data)) return task.data;
    return legacyRenderers.openai_video(task);
  },
};

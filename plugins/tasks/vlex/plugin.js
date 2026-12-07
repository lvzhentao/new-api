// Vlex (self-hosted vlexai2api aggregator) video generation.
//
// The upstream exposes one OpenAI/xAI-shaped asynchronous API for every video
// model: POST {base}/v1/videos/generations returns the library object with a
// numeric `state`, and GET {base}/v1/videos/{id} returns the same object once
// the render exists (`state: 3`, `output_file.url`). There is no provider-side
// per-second usage report: the request duration is what the task bills, so the
// submission facts are frozen from the request and completion re-reads them
// from the persisted `params`.

const VIDEO_MODELS = [
  "kling-3.0/video",
  "kling/v3-turbo-text-to-video",
  "kling-2.6/text-to-video",
  "kling-3.0/motion-control",
  "topaz/video-upscale",
  "omnihuman-1-5",
  "volcengine/video-to-video-lip-sync",
  "bytedance/seedance-2-5",
  "bytedance/seedance-2-mini",
  "bytedance/seedance-2-fast",
  "bytedance/seedance-2",
  "wan/2-7-text-to-video",
  "wan/2-7-image-to-video",
  "wan/2-7-r2v",
  "wan/2-7-videoedit",
  "wan/3-0-video",
  "happyhorse-1-1/text-to-video",
  "happyhorse/text-to-video",
  "grok-imagine-video-1-5-preview",
  "kling/ai-avatar-standard",
  "hailuo/2-3-image-to-video-standard",
  "veo3_fast",
  "veo3",
  "runway/gen4-aleph",
  "runway-duration-5-generate",
  "google/gemini-omni-flash-1-1",
  "pixverse-v6/text-to-video",
  "minimax-h3/text-to-video",
  "run/kling-4-video",
  "run/kling-4-omni-video",
  "topaz/proteus",
  "topaz/starlight-precise-2-6",
  "topaz/nyx",
  "topaz/apollo",
  "topaz/themis-2",
  "topaz/object-removal",
  "beeble/switchx-video",
];

// `state` from the upstream library: 0 is queued, 3 is finished. Anything
// below zero is a failed render.
const STATE_FINISHED = 3;
const DEFAULT_SECONDS = 5;
const MAX_SECONDS = 3600;

export const meta = {
  apiVersion: 1,
  key: "vlex",
  name: "Vlex",
  icon: "text:VX",
  description: {
    en: "Video generation through the Vlex aggregator gateway",
    zh: "通过 Vlex 聚合网关生成视频",
  },
  version: "1.0.1",
  author: { name: "klao" },
  models: VIDEO_MODELS,
  fetchMode: "per_task",
  protocols: ["openai_video"],
  usageSchema: {
    seconds: {
      type: "number",
      unit: "second",
      description: { en: "Video generation unit price", zh: "视频生成单价" },
    },
  },
  routes: [
    {
      method: "POST",
      path: "/vlex/v1/videos/generations",
      type: "submit",
      decode: "submitVideo",
      render: "videoCreated",
    },
    {
      method: "GET",
      path: "/vlex/v1/videos/:task_id",
      type: "query",
      render: "videoStatus",
    },
  ],
};

// OpenAI clients send `size`; the gateway expects a ratio. Only the common
// landscape/portrait/square sizes are translated, everything else is passed
// through untouched so the upstream reports its own validation error.
const SIZE_RATIOS = {
  "1280x720": "16:9",
  "1920x1080": "16:9",
  "720x1280": "9:16",
  "1080x1920": "9:16",
  "1024x1024": "1:1",
  "1024x1792": "9:16",
  "1792x1024": "16:9",
};

function trimmed(value) {
  return String(value === undefined || value === null ? "" : value).trim();
}

function isObject(value) {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function normalizeSeconds(request) {
  const raw = request.seconds !== undefined ? request.seconds : request.duration;
  if (raw === undefined || raw === null || raw === "") return DEFAULT_SECONDS;
  const seconds = Number(raw);
  if (!Number.isFinite(seconds) || seconds <= 0 || seconds > MAX_SECONDS) {
    throw new Error("seconds must be between 1 and " + MAX_SECONDS);
  }
  return seconds;
}

function buildRequest(model, request) {
  // Parameter passthrough: the client body reaches the gateway as it was sent,
  // with two compatibility rewrites (model identity and OpenAI naming).
  const body = Object.assign({}, request);
  body.model = model;
  body.duration = normalizeSeconds(request);
  delete body.seconds;
  const ratio = trimmed(body.aspect_ratio);
  if (!ratio && trimmed(body.size) && SIZE_RATIOS[trimmed(body.size)]) {
    body.aspect_ratio = SIZE_RATIOS[trimmed(body.size)];
  }
  delete body.size;
  if (!trimmed(body.prompt) && !body.image && !body.input_reference && !body.frames) {
    throw new Error("field prompt or a reference image is required");
  }
  return body;
}

function decodeSubmit(ctx) {
  if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
  const request = ctx.body.value;
  if (!isObject(request)) throw new Error("request body must be an object");
  const model = trimmed(ctx.model) || trimmed(request.model);
  if (!model) throw new Error("model is required");
  return {
    kind: "submit",
    model: model,
    action: request.image || request.input_reference || request.frames ? "image_to_video" : "text_to_video",
    requestBody: buildRequest(model, request),
  };
}



export function buildSubmitRequest(ctx) {
  const request = ctx.requestBody || {};
  const body = Object.assign({}, request, { model: ctx.upstreamModel || ctx.model || request.model });
  return {
    url: ctx.baseUrl + "/v1/videos/generations",
    method: "POST",
    headers: { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json" },
    body: body,
  };
}

export function parseSubmitResponse(ctx, resp) {
  const body = isObject(resp.body) ? resp.body : {};
  const taskId = trimmed(body.id) || trimmed(body.task_id);
  if (!taskId) throw new Error("task id is empty");
  return { taskId: taskId, taskData: body, state: { model: trimmed(body.model) } };
}

export function buildQueryRequest(ctx) {
  return {
    url: ctx.baseUrl + "/v1/videos/" + encodeURIComponent(ctx.taskId),
    method: "GET",
    headers: { Authorization: "Bearer " + ctx.apiKey },
  };
}

export function parseTaskResult(ctx, body) {
  const data = isObject(body) ? body : {};
  const state = Number(data.state);
  if (data.error && !data.output_file) {
    return { status: "FAILURE", reason: trimmed(data.error.message || data.error) || "video generation failed" };
  }
  if (Number.isFinite(state) && state < 0) {
    return { status: "FAILURE", reason: "video generation failed" };
  }
  if (Number.isFinite(state) && state >= STATE_FINISHED) {
    return { status: "SUCCESS" };
  }
  const result = { status: Number.isFinite(state) && state > 0 ? "IN_PROGRESS" : "QUEUED" };
  const progress = Number(data.progress);
  if (Number.isFinite(progress) && progress > 0 && progress < 100) result.progress = progress + "%";
  return result;
}

export function extractUsage(ctx) {
  const request = ctx.requestBody || {};
  return { seconds: normalizeSeconds(request) };
}

export function extractUsageOnComplete(task, result, body) {
  const params = isObject(body) && isObject(body.params) ? body.params : {};
  const seconds = Number(params.duration);
  if (Number.isFinite(seconds) && seconds > 0 && seconds <= MAX_SECONDS) return { seconds: seconds };
  return { seconds: DEFAULT_SECONDS };
}

function outputURL(data) {
  if (!isObject(data)) return "";
  if (isObject(data.output_file)) return trimmed(data.output_file.url);
  const files = Array.isArray(data.output_files) ? data.output_files : [];
  for (const file of files) {
    if (isObject(file) && trimmed(file.url)) return trimmed(file.url);
  }
  return "";
}

// The host owns id/object/model/status/progress/created_at/completed_at; the
// vendor fields are kept so clients can read the render URL and upstream state.
function renderVideo(ctx, task) {
  const data = isObject(task.data) ? task.data : {};
  const url = outputURL(data);
  const output = {};
  if (url) output.url = url;
  if (data.state !== undefined) output.state = data.state;
  if (data.cost !== undefined) output.cost = data.cost;
  if (isObject(data.output_file)) output.output_file = data.output_file;
  if (Array.isArray(data.output_files)) output.output_files = data.output_files;
  if (isObject(data.params)) output.params = data.params;
  if (trimmed(data.title)) output.title = trimmed(data.title);
  return output;
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" ? [{ key: "video", type: "video", mimeType: "video/mp4" }] : [];
}

// The render is served from a public CDN object, so the content request needs
// neither the channel key nor the vendor host allowlist.
export function buildContentRequest(ctx) {
  const url = outputURL(ctx.data);
  if (!url) throw new Error("artifact_not_found");
  const method = ctx.clientRequest && ctx.clientRequest.method ? String(ctx.clientRequest.method).toUpperCase() : "GET";
  return { url: url, method: method === "HEAD" ? "HEAD" : "GET", credentialless: true };
}

export const protocols = {
  openai_video: {
    decodeRequest: function (ctx) {
      return decodeSubmit(ctx);
    },
    render: function (ctx, task) {
      return renderVideo(ctx, task);
    },
  },
};

export const native = {
  submitVideo(ctx) {
    return decodeSubmit(ctx);
  },
  videoCreated(ctx, task) {
    return { id: task.task_id, object: "video", task_id: task.task_id, state: task.data ? task.data.state : 0 };
  },
  videoStatus(ctx, task) {
    return isObject(task.data) ? task.data : {};
  },
};

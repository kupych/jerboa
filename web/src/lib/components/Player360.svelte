<script lang="ts">
  import { onMount } from "svelte";
  import { formatTimestamp } from "../utils/format";

  export interface VideoMarker {
    id: string;
    timestamp_ms: number;
    label: string;
    kind: "comment" | "chapter";
    yaw_deg?: number | null;
    pitch_deg?: number | null;
    fov_deg?: number | null;
  }

  export interface VideoRegion {
    start_ms: number;
    end_ms: number;
    label: string;
    color: string;
  }

  let {
    src,
    poster = "",
    projection = "equirect360",
    markers = [],
    regions = [],
    initialTimeMs = 0,
    onTimeUpdate,
    onViewChange,
  }: {
    src: string;
    poster?: string;
    projection?: string;
    markers?: VideoMarker[];
    regions?: VideoRegion[];
    initialTimeMs?: number;
    onTimeUpdate?: (ms: number) => void;
    onViewChange?: (yawDeg: number, pitchDeg: number, fovDeg: number) => void;
  } = $props();

  let containerEl = $state<HTMLDivElement | null>(null);
  let canvasEl = $state<HTMLCanvasElement | null>(null);
  let videoEl = $state<HTMLVideoElement | null>(null);

  // Playback state
  let playing = $state(false);
  let currentTime = $state(0);
  let duration = $state(0);
  let bufferedPct = $state(0);
  let volume = $state(1);
  let muted = $state(false);
  let playbackRate = $state(1);
  let loading = $state(true);
  let errorMsg = $state("");
  let isFullscreen = $state(false);
  let showControls = $state(true);
  let hideTimer: ReturnType<typeof setTimeout> | null = null;

  // HLS quality state
  let hlsLevels = $state<Array<{ index: number; label: string; height: number }>>([]);
  let selectedLevel = $state(-1); // -1 = auto
  let activeLevel = $state(-1);
  let hlsInstance: any = null;

  // 360 camera state (radians internally; exposed in degrees)
  let yaw = 0; // 0 = center (+Z), + = right
  let pitch = 0; // 0 = horizon, + = up
  let roll = 0;
  let fovDeg = $state(90);
  let yawDeg = $state(0);
  let pitchDeg = $state(0);

  // Drag & inertia
  let dragging = false;
  let dragMoved = false;
  let lastPointerX = 0;
  let lastPointerY = 0;
  let velYaw = 0;
  let velPitch = 0;
  let activePointers = new Map<number, { x: number; y: number }>();
  let pinchStartDist = 0;
  let pinchStartFov = 90;

  // Gyroscope
  let gyroSupported = $state(false);
  let gyroEnabled = $state(false);
  let gyroError = $state("");
  let gyroYawOffset = 0;
  let gyroRefReady = false;
  let gyroRawYaw = 0;
  let gyroRawPitch = 0;
  let gyroRawRoll = 0;

  const is360 = $derived(projection === "equirect360");
  const RAD = Math.PI / 180;
  const DEG = 180 / Math.PI;

  function clamp(v: number, lo: number, hi: number): number {
    return Math.max(lo, Math.min(hi, v));
  }

  function wrapAngleRad(a: number): number {
    while (a > Math.PI) a -= 2 * Math.PI;
    while (a < -Math.PI) a += 2 * Math.PI;
    return a;
  }

  function syncViewState() {
    yaw = wrapAngleRad(yaw);
    pitch = clamp(pitch, -85 * RAD, 85 * RAD);
    yawDeg = Math.round(yaw * DEG);
    pitchDeg = Math.round(pitch * DEG);
    onViewChange?.(yawDeg, pitchDeg, Math.round(fovDeg));
  }

  export function seekTo(ms: number, targetYawDeg?: number | null, targetPitchDeg?: number | null, targetFovDeg?: number | null) {
    if (videoEl) {
      videoEl.currentTime = Math.max(0, ms / 1000);
      currentTime = videoEl.currentTime;
    }
    if (targetYawDeg != null) {
      yaw = targetYawDeg * RAD;
      if (gyroEnabled) gyroYawOffset = yaw - gyroRawYaw;
    }
    if (targetPitchDeg != null) {
      pitch = clamp(targetPitchDeg * RAD, -85 * RAD, 85 * RAD);
    }
    if (targetFovDeg != null) {
      fovDeg = clamp(targetFovDeg, 35, 120);
    }
    velYaw = 0;
    velPitch = 0;
    syncViewState();
  }

  export function getCurrentView(): { ms: number; yawDeg: number; pitchDeg: number; fovDeg: number } {
    return {
      ms: Math.round((videoEl?.currentTime ?? currentTime) * 1000),
      yawDeg: Math.round(yaw * DEG),
      pitchDeg: Math.round(pitch * DEG),
      fovDeg: Math.round(fovDeg),
    };
  }

  function recenter() {
    yaw = 0;
    pitch = 0;
    roll = 0;
    fovDeg = 90;
    velYaw = 0;
    velPitch = 0;
    if (gyroEnabled) {
      gyroYawOffset = -gyroRawYaw;
    }
    syncViewState();
  }

  function togglePlay() {
    if (!videoEl) return;
    if (videoEl.paused) {
      videoEl.play().catch((e) => {
        errorMsg = e?.message || "Playback blocked";
      });
    } else {
      videoEl.pause();
    }
    bumpControls();
  }

  function setQuality(levelIndex: number) {
    selectedLevel = levelIndex;
    if (hlsInstance) {
      hlsInstance.currentLevel = levelIndex;
    }
  }

  function cycleRate() {
    const rates = [0.5, 0.75, 1, 1.25, 1.5, 2];
    const next = rates[(rates.indexOf(playbackRate) + 1) % rates.length];
    playbackRate = next;
    if (videoEl) videoEl.playbackRate = next;
  }

  function toggleMute() {
    if (!videoEl) return;
    muted = !muted;
    videoEl.muted = muted;
  }

  function onVolumeInput(e: Event) {
    const val = parseFloat((e.target as HTMLInputElement).value);
    volume = val;
    muted = val === 0;
    if (videoEl) {
      videoEl.volume = val;
      videoEl.muted = muted;
    }
  }

  function onSeekInput(e: Event) {
    if (!videoEl || !duration) return;
    const val = parseFloat((e.target as HTMLInputElement).value);
    videoEl.currentTime = val;
    currentTime = val;
    onTimeUpdate?.(Math.round(val * 1000));
  }

  async function toggleFullscreen() {
    if (!containerEl) return;
    try {
      if (document.fullscreenElement) {
        await document.exitFullscreen();
      } else {
        await containerEl.requestFullscreen();
      }
    } catch {
      // Ignore fullscreen denial
    }
  }

  function bumpControls() {
    showControls = true;
    if (hideTimer) clearTimeout(hideTimer);
    if (playing) {
      hideTimer = setTimeout(() => {
        showControls = false;
      }, 3000);
    }
  }

  // --- Gyroscope / Accelerometer ---
  function handleDeviceOrientation(ev: DeviceOrientationEvent) {
    if (!gyroEnabled || ev.alpha == null || ev.beta == null || ev.gamma == null) return;

    const alpha = ev.alpha * RAD;
    const beta = ev.beta * RAD;
    const gamma = ev.gamma * RAD;
    const screenAngle = ((screen.orientation?.angle ?? (window as any).orientation ?? 0) as number) * RAD;

    // Build camera forward & up vectors from W3C Z-X'-Y'' device orientation.
    const cZ = Math.cos(alpha), sZ = Math.sin(alpha);
    const cX = Math.cos(beta), sX = Math.sin(beta);
    const cY = Math.cos(gamma), sY = Math.sin(gamma);

    // Rotation matrix R = Rz(alpha) * Rx(beta) * Ry(gamma)
    // Device -Z axis (rear camera looking outward) in ENU world coordinates:
    let fx = -(cZ * sY + sZ * sX * cY);
    let fy = -(sZ * sY - cZ * sX * cY);
    let fz = -(cX * cY);

    // Device +Y axis (top of phone) in ENU world coordinates:
    let ux = -sZ * cX;
    let uy = cZ * cX;
    let uz = sX;

    // Compensate for landscape screen rotation around device Z.
    if (screenAngle !== 0) {
      const rx = cZ * cY - sZ * sX * sY;
      const ry = sZ * cY + cZ * sX * sY;
      const rz = -cX * sY;
      const cs = Math.cos(-screenAngle);
      const sn = Math.sin(-screenAngle);
      const nux = ux * cs + rx * sn;
      const nuy = uy * cs + ry * sn;
      const nuz = uz * cs + rz * sn;
      ux = nux; uy = nuy; uz = nuz;
    }

    // Map ENU (X=east, Y=north, Z=up) to spherical yaw/pitch/roll.
    const newPitch = Math.asin(clamp(fz, -1, 1));
    const newYaw = -Math.atan2(fx, fy);

    // Compute roll from projected up vs world up (0, 0, 1).
    const rightX = fy * 1 - fz * 0;
    const rightY = fz * 0 - fx * 1;
    const rightLen = Math.hypot(rightX, rightY);
    let newRoll = 0;
    if (rightLen > 1e-4) {
      const rnx = rightX / rightLen;
      const rny = rightY / rightLen;
      const upProjX = -fz * rny;
      const upProjY = fz * rnx;
      const upProjZ = fx * rny - fy * rnx;
      const dotR = ux * rnx + uy * rny;
      const dotU = ux * upProjX + uy * upProjY + uz * upProjZ;
      newRoll = Math.atan2(dotR, dotU);
    }

    gyroRawYaw = newYaw;
    gyroRawPitch = newPitch;
    gyroRawRoll = newRoll;

    if (!gyroRefReady) {
      gyroYawOffset = yaw - gyroRawYaw;
      gyroRefReady = true;
    }

    yaw = wrapAngleRad(gyroRawYaw + gyroYawOffset);
    pitch = clamp(gyroRawPitch, -85 * RAD, 85 * RAD);
    roll = gyroRawRoll;
    syncViewState();
  }

  async function toggleGyro() {
    gyroError = "";
    if (gyroEnabled) {
      gyroEnabled = false;
      roll = 0;
      gyroRefReady = false;
      return;
    }
    try {
      const DOE = DeviceOrientationEvent as any;
      if (typeof DOE?.requestPermission === "function") {
        const res = await DOE.requestPermission();
        if (res !== "granted") {
          gyroError = "motion permission denied";
          return;
        }
      }
      gyroRefReady = false;
      gyroEnabled = true;
    } catch (e: any) {
      gyroError = e?.message || "gyro unavailable";
    }
  }

  // --- Pointer / Touch / Wheel pan & zoom ---
  function onPointerDown(e: PointerEvent) {
    if (!is360) return;
    if ((e.target as HTMLElement)?.closest("[data-player-controls]")) return;
    (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId);
    activePointers.set(e.pointerId, { x: e.clientX, y: e.clientY });

    if (activePointers.size === 1) {
      dragging = true;
      dragMoved = false;
      lastPointerX = e.clientX;
      lastPointerY = e.clientY;
      velYaw = 0;
      velPitch = 0;
    } else if (activePointers.size === 2) {
      dragging = false;
      const pts = [...activePointers.values()];
      pinchStartDist = Math.hypot(pts[1].x - pts[0].x, pts[1].y - pts[0].y);
      pinchStartFov = fovDeg;
    }
    bumpControls();
  }

  function onPointerMove(e: PointerEvent) {
    if (!is360) return;
    bumpControls();
    if (!activePointers.has(e.pointerId)) return;
    activePointers.set(e.pointerId, { x: e.clientX, y: e.clientY });

    if (activePointers.size === 2 && pinchStartDist > 0) {
      const pts = [...activePointers.values()];
      const dist = Math.hypot(pts[1].x - pts[0].x, pts[1].y - pts[0].y);
      if (dist > 0) {
        fovDeg = clamp(pinchStartFov * (pinchStartDist / dist), 35, 120);
        syncViewState();
      }
      return;
    }

    if (!dragging) return;
    const dx = e.clientX - lastPointerX;
    const dy = e.clientY - lastPointerY;
    lastPointerX = e.clientX;
    lastPointerY = e.clientY;
    if (Math.abs(dx) > 2 || Math.abs(dy) > 2) dragMoved = true;

    const h = Math.max(200, canvasEl?.clientHeight ?? 480);
    const scale = (fovDeg * RAD) / h;
    const dYaw = -dx * scale;
    const dPitch = dy * scale;

    if (gyroEnabled) {
      gyroYawOffset += dYaw;
      yaw = wrapAngleRad(gyroRawYaw + gyroYawOffset);
    } else {
      yaw = wrapAngleRad(yaw + dYaw);
      pitch = clamp(pitch + dPitch, -85 * RAD, 85 * RAD);
      velYaw = dYaw;
      velPitch = dPitch;
    }
    syncViewState();
  }

  function onPointerUp(e: PointerEvent) {
    activePointers.delete(e.pointerId);
    if (activePointers.size < 2) pinchStartDist = 0;
    if (activePointers.size === 0) {
      if (dragging && !dragMoved) {
        togglePlay();
      }
      dragging = false;
    }
  }

  function onWheel(e: WheelEvent) {
    if (!is360) return;
    e.preventDefault();
    fovDeg = clamp(fovDeg + e.deltaY * 0.05, 35, 120);
    syncViewState();
    bumpControls();
  }

  function onKeyDown(e: KeyboardEvent) {
    const tag = (e.target as HTMLElement)?.tagName;
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;

    switch (e.key) {
      case " ":
      case "k":
        e.preventDefault();
        togglePlay();
        break;
      case "ArrowLeft":
      case "j":
        e.preventDefault();
        if (videoEl) videoEl.currentTime = Math.max(0, videoEl.currentTime - 5);
        break;
      case "ArrowRight":
      case "l":
        e.preventDefault();
        if (videoEl) videoEl.currentTime = Math.min(duration || 0, videoEl.currentTime + 5);
        break;
      case "a":
        if (is360) { yaw -= 8 * RAD; syncViewState(); }
        break;
      case "d":
        if (is360) { yaw += 8 * RAD; syncViewState(); }
        break;
      case "w":
        if (is360) { pitch += 6 * RAD; syncViewState(); }
        break;
      case "s":
        if (is360) { pitch -= 6 * RAD; syncViewState(); }
        break;
      case "+":
      case "=":
        if (is360) { fovDeg = clamp(fovDeg - 8, 35, 120); syncViewState(); }
        break;
      case "-":
        if (is360) { fovDeg = clamp(fovDeg + 8, 35, 120); syncViewState(); }
        break;
      case "r":
        if (is360) recenter();
        break;
      case "f":
        e.preventDefault();
        toggleFullscreen();
        break;
      case "m":
        toggleMute();
        break;
    }
  }

  // --- WebGL Equirectangular Renderer ---
  function initWebGL(canvas: HTMLCanvasElement, video: HTMLVideoElement): () => void {
    const gl = canvas.getContext("webgl", { antialias: false, alpha: false, preserveDrawingBuffer: false });
    if (!gl) {
      errorMsg = "WebGL is not available in this browser";
      return () => {};
    }

    const vsSrc = `
      attribute vec2 a_pos;
      varying vec2 v_uv;
      void main() {
        v_uv = a_pos * 0.5 + 0.5;
        gl_Position = vec4(a_pos, 0.0, 1.0);
      }
    `;
    const fsSrc = `
      precision highp float;
      uniform sampler2D u_tex;
      uniform float u_aspect;
      uniform float u_tanHalfFov;
      uniform mat3 u_rot;
      varying vec2 v_uv;
      const float PI = 3.141592653589793;
      const float TWO_PI = 6.283185307179586;

      void main() {
        vec2 ndc = vec2(v_uv.x * 2.0 - 1.0, v_uv.y * 2.0 - 1.0);
        vec3 ray = normalize(vec3(ndc.x * u_aspect * u_tanHalfFov, ndc.y * u_tanHalfFov, 1.0));
        vec3 w = u_rot * ray;
        float lon = atan(w.x, w.z);
        float lat = asin(clamp(w.y, -1.0, 1.0));
        float u = fract(0.5 + lon / TWO_PI);
        float v = clamp(0.5 - lat / PI, 0.0005, 0.9995);
        gl_FragColor = texture2D(u_tex, vec2(u, v));
      }
    `;

    function compile(type: number, source: string): WebGLShader {
      const sh = gl!.createShader(type)!;
      gl!.shaderSource(sh, source);
      gl!.compileShader(sh);
      return sh;
    }

    const vs = compile(gl.VERTEX_SHADER, vsSrc);
    const fs = compile(gl.FRAGMENT_SHADER, fsSrc);
    const prog = gl.createProgram()!;
    gl.attachShader(prog, vs);
    gl.attachShader(prog, fs);
    gl.linkProgram(prog);
    gl.useProgram(prog);

    const buf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, buf);
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 3, -1, -1, 3]), gl.STATIC_DRAW);
    const locPos = gl.getAttribLocation(prog, "a_pos");
    gl.enableVertexAttribArray(locPos);
    gl.vertexAttribPointer(locPos, 2, gl.FLOAT, false, 0, 0);

    const tex = gl.createTexture();
    gl.bindTexture(gl.TEXTURE_2D, tex);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    // 1x1 dark placeholder before first video frame
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, 1, 1, 0, gl.RGBA, gl.UNSIGNED_BYTE, new Uint8Array([10, 12, 14, 255]));

    const uAspect = gl.getUniformLocation(prog, "u_aspect");
    const uTanHalfFov = gl.getUniformLocation(prog, "u_tanHalfFov");
    const uRot = gl.getUniformLocation(prog, "u_rot");
    const rotMat = new Float32Array(9);

    let rafId = 0;
    let alive = true;

    function renderFrame() {
      if (!alive) return;
      rafId = requestAnimationFrame(renderFrame);

      // Gentle drag inertia
      if (!dragging && !gyroEnabled && (Math.abs(velYaw) > 1e-4 || Math.abs(velPitch) > 1e-4)) {
        yaw = wrapAngleRad(yaw + velYaw);
        pitch = clamp(pitch + velPitch, -85 * RAD, 85 * RAD);
        velYaw *= 0.9;
        velPitch *= 0.9;
        syncViewState();
      }

      const dpr = Math.min(window.devicePixelRatio || 1, 2);
      const w = Math.max(1, Math.floor(canvas.clientWidth * dpr));
      const h = Math.max(1, Math.floor(canvas.clientHeight * dpr));
      if (canvas.width !== w || canvas.height !== h) {
        canvas.width = w;
        canvas.height = h;
        gl!.viewport(0, 0, w, h);
      }

      if (video.readyState >= video.HAVE_CURRENT_DATA && video.videoWidth > 0) {
        gl!.bindTexture(gl!.TEXTURE_2D, tex);
        try {
          gl!.texImage2D(gl!.TEXTURE_2D, 0, gl!.RGBA, gl!.RGBA, gl!.UNSIGNED_BYTE, video);
        } catch {
          // Cross-origin or transient decode frame error
        }
      }

      // Column-major rotation matrix R = Ry(yaw) * Rx(-pitch) * Rz(roll)
      // Looking down +Z: positive yaw turns right (+X), positive pitch looks up (+Y).
      const cy = Math.cos(yaw), sy = Math.sin(yaw);
      const cp = Math.cos(-pitch), sp = Math.sin(-pitch);
      const cr = Math.cos(roll), sr = Math.sin(roll);

      // Ry * Rx
      const a00 = cy,      a01 = sy * sp, a02 = sy * cp;
      const a10 = 0,       a11 = cp,      a12 = -sp;
      const a20 = -sy,     a21 = cy * sp, a22 = cy * cp;

      // (Ry * Rx) * Rz  (stored column-major for GLSL mat3)
      rotMat[0] = a00 * cr + a01 * sr;
      rotMat[1] = a10 * cr + a11 * sr;
      rotMat[2] = a20 * cr + a21 * sr;

      rotMat[3] = -a00 * sr + a01 * cr;
      rotMat[4] = -a10 * sr + a11 * cr;
      rotMat[5] = -a20 * sr + a21 * cr;

      rotMat[6] = a02;
      rotMat[7] = a12;
      rotMat[8] = a22;

      gl!.uniform1f(uAspect, w / h);
      gl!.uniform1f(uTanHalfFov, Math.tan((fovDeg * RAD) * 0.5));
      gl!.uniformMatrix3fv(uRot, false, rotMat);
      gl!.drawArrays(gl!.TRIANGLES, 0, 3);
    }

    rafId = requestAnimationFrame(renderFrame);

    return () => {
      alive = false;
      cancelAnimationFrame(rafId);
      gl.deleteTexture(tex);
      gl.deleteBuffer(buf);
      gl.deleteProgram(prog);
      gl.deleteShader(vs);
      gl.deleteShader(fs);
    };
  }

  onMount(() => {
    gyroSupported = typeof window !== "undefined" && "DeviceOrientationEvent" in window;

    const onFsChange = () => {
      isFullscreen = Boolean(document.fullscreenElement);
    };
    document.addEventListener("fullscreenchange", onFsChange);
    window.addEventListener("deviceorientation", handleDeviceOrientation);
    window.addEventListener("keydown", onKeyDown);

    let stopGL: (() => void) | null = null;
    if (is360 && canvasEl && videoEl) {
      stopGL = initWebGL(canvasEl, videoEl);
    }

    let cancelled = false;
    (async () => {
      if (!videoEl || !src) return;
      loading = true;
      errorMsg = "";

      try {
        const { default: Hls } = await import("hls.js");
        if (cancelled || !videoEl) return;

        if (Hls.isSupported()) {
          const hls = new Hls({
            enableWorker: true,
            maxBufferLength: 24,
            maxMaxBufferLength: 45,
          });
          hlsInstance = hls;
          hls.loadSource(src);
          hls.attachMedia(videoEl);

          hls.on(Hls.Events.MANIFEST_PARSED, (_: any, data: any) => {
            loading = false;
            hlsLevels = (data.levels || []).map((lvl: any, i: number) => ({
              index: i,
              height: lvl.height || 0,
              label: lvl.height ? `${lvl.height}p` : `tier ${i + 1}`,
            }));
          });
          hls.on(Hls.Events.LEVEL_SWITCHED, (_: any, data: any) => {
            activeLevel = data.level;
          });
          hls.on(Hls.Events.ERROR, (_: any, data: any) => {
            if (data.fatal) {
              if (data.type === Hls.ErrorTypes.NETWORK_ERROR) {
                hls.startLoad();
              } else if (data.type === Hls.ErrorTypes.MEDIA_ERROR) {
                hls.recoverMediaError();
              } else {
                errorMsg = `Stream error: ${data.details || "failed to load"}`;
                loading = false;
              }
            }
          });
        } else if (videoEl.canPlayType("application/vnd.apple.mpegurl")) {
          // Safari / iOS native HLS
          videoEl.src = src;
          loading = false;
        } else {
          errorMsg = "HLS video playback is not supported in this browser.";
          loading = false;
        }
      } catch (e: any) {
        if (!cancelled) {
          errorMsg = e?.message || "Failed to initialize video player";
          loading = false;
        }
      }
    })();

    return () => {
      cancelled = true;
      if (hideTimer) clearTimeout(hideTimer);
      stopGL?.();
      if (hlsInstance) {
        hlsInstance.destroy();
        hlsInstance = null;
      }
      document.removeEventListener("fullscreenchange", onFsChange);
      window.removeEventListener("deviceorientation", handleDeviceOrientation);
      window.removeEventListener("keydown", onKeyDown);
    };
  });

  function onVideoTimeUpdate() {
    if (!videoEl) return;
    currentTime = videoEl.currentTime;
    if (videoEl.buffered.length > 0 && duration > 0) {
      bufferedPct = (videoEl.buffered.end(videoEl.buffered.length - 1) / duration) * 100;
    }
    onTimeUpdate?.(Math.round(currentTime * 1000));
  }

  let appliedInitialSeek = false;
  function onVideoLoadedMeta() {
    if (!videoEl) return;
    duration = Number.isFinite(videoEl.duration) ? videoEl.duration : 0;
    if (!appliedInitialSeek && initialTimeMs > 0) {
      appliedInitialSeek = true;
      videoEl.currentTime = initialTimeMs / 1000;
      currentTime = videoEl.currentTime;
    }
    loading = false;
  }

  const progressPct = $derived(duration > 0 ? (currentTime / duration) * 100 : 0);
</script>

<!-- svelte-ignore a11y_no_static_element_interactions -->
<div
  bind:this={containerEl}
  class="relative w-full aspect-video bg-black border border-border overflow-hidden select-none touch-none group"
  onpointerdown={onPointerDown}
  onpointermove={onPointerMove}
  onpointerup={onPointerUp}
  onpointercancel={onPointerUp}
  onwheel={onWheel}
>
  <!-- Underlying video element (hidden in 360 mode, visible in flat mode) -->
  <video
    bind:this={videoEl}
    crossorigin="anonymous"
    playsinline
    preload="metadata"
    poster={poster || undefined}
    class={is360 ? "sr-only" : "w-full h-full object-contain"}
    onplay={() => { playing = true; bumpControls(); }}
    onpause={() => { playing = false; showControls = true; }}
    onwaiting={() => (loading = true)}
    onplaying={() => (loading = false)}
    oncanplay={() => (loading = false)}
    onloadedmetadata={onVideoLoadedMeta}
    ontimeupdate={onVideoTimeUpdate}
    onclick={!is360 ? togglePlay : undefined}
  ></video>

  {#if is360}
    <canvas bind:this={canvasEl} class="w-full h-full block cursor-grab active:cursor-grabbing"></canvas>
  {/if}

  <!-- Top HUD bar: 360 compass readout + quick actions -->
  <div
    data-player-controls
    class="absolute top-0 inset-x-0 flex items-center justify-between gap-2 px-3 py-2 bg-gradient-to-b from-black/80 via-black/40 to-transparent transition-opacity duration-200 {showControls || !playing ? 'opacity-100' : 'opacity-0 pointer-events-none'}"
  >
    <div class="flex items-center gap-2">
      {#if is360}
        <span class="px-1.5 py-0.5 bg-accent/20 border border-accent/50 text-accent text-[10px] font-bold tracking-widest font-mono">360°</span>
        <span class="text-[11px] font-semibold font-mono text-white/75 tabular-nums hidden sm:inline">
          YAW {yawDeg >= 0 ? "+" : ""}{yawDeg}° · PITCH {pitchDeg >= 0 ? "+" : ""}{pitchDeg}° · FOV {Math.round(fovDeg)}°
        </span>
      {/if}
    </div>
    <div class="flex items-center gap-1.5">
      {#if is360}
        <button
          type="button"
          onclick={recenter}
          title="Recenter view (R)"
          class="px-2 py-1 bg-black/60 hover:bg-black/90 border border-white/20 text-[11px] font-semibold text-white/85 hover:text-accent transition-colors font-mono"
        >CENTER</button>
        {#if gyroSupported}
          <button
            type="button"
            onclick={toggleGyro}
            title="Toggle gyroscope motion look"
            class="px-2 py-1 border text-[11px] font-semibold transition-colors font-mono {gyroEnabled ? 'bg-accent text-bg-primary border-accent' : 'bg-black/60 hover:bg-black/90 border-white/20 text-white/85 hover:text-accent'}"
          >GYRO</button>
        {/if}
      {/if}
    </div>
  </div>

  <!-- Center play overlay / loading spinner / error -->
  {#if errorMsg}
    <div class="absolute inset-0 flex items-center justify-center bg-black/75 p-4 text-center pointer-events-none">
      <div class="border border-danger/60 bg-black/90 px-4 py-3 max-w-md">
        <div class="text-xs font-bold tracking-widest text-danger font-mono uppercase">STREAM ERROR</div>
        <p class="text-xs font-semibold text-white/80 mt-1">{errorMsg}</p>
      </div>
    </div>
  {:else if loading && !playing}
    <div class="absolute inset-0 flex items-center justify-center pointer-events-none">
      <div class="px-3 py-1.5 bg-black/70 border border-accent/40 text-xs font-semibold font-mono text-accent tracking-widest animate-pulse">
        LOADING STREAM…
      </div>
    </div>
  {:else if !playing}
    <button
      type="button"
      data-player-controls
      onclick={togglePlay}
      aria-label="Play video"
      class="absolute inset-0 m-auto w-14 h-14 bg-black/65 hover:bg-accent text-white hover:text-bg-primary border border-white/30 hover:border-accent flex items-center justify-center transition-colors"
    >
      <svg width="24" height="24" viewBox="0 0 24 24" fill="currentColor"><polygon points="6,4 20,12 6,20" /></svg>
    </button>
  {/if}

  {#if gyroError}
    <div class="absolute top-11 right-3 bg-black/85 border border-danger/50 px-2.5 py-1 text-[11px] font-semibold text-danger">
      {gyroError}
    </div>
  {/if}

  <!-- Bottom transport + scrubber + quality -->
  <div
    data-player-controls
    class="absolute bottom-0 inset-x-0 bg-gradient-to-t from-black/90 via-black/70 to-transparent pt-6 pb-2.5 px-3 transition-opacity duration-200 {showControls || !playing ? 'opacity-100' : 'opacity-0 pointer-events-none'}"
  >
    <!-- Timeline bar with chapter & comment markers -->
    <div class="relative h-5 flex items-center mb-1.5">
      <div class="relative w-full h-1.5 bg-white/20">
        {#if duration > 0}
          {#each regions as reg}
            {@const leftPct = clamp((reg.start_ms / 1000 / duration) * 100, 0, 100)}
            {@const widthPct = clamp(((reg.end_ms - reg.start_ms) / 1000 / duration) * 100, 0, 100 - leftPct)}
            {#if widthPct > 0}
              <div
                class="absolute -inset-y-1 pointer-events-none"
                style="left: {leftPct}%; width: {widthPct}%; background: {reg.color};"
                title={reg.label}
              ></div>
            {/if}
          {/each}
        {/if}
        <div class="absolute inset-y-0 left-0 bg-white/30" style="width: {bufferedPct}%"></div>
        <div class="absolute inset-y-0 left-0 bg-accent" style="width: {progressPct}%"></div>

        {#if duration > 0}
          {#each markers as m (m.id)}
            {@const pct = clamp((m.timestamp_ms / 1000 / duration) * 100, 0, 100)}
            <button
              type="button"
              title="{formatTimestamp(m.timestamp_ms)} — {m.label}"
              onclick={(e) => { e.stopPropagation(); seekTo(m.timestamp_ms, m.yaw_deg, m.pitch_deg, m.fov_deg); }}
              class="absolute top-1/2 -translate-y-1/2 -translate-x-1/2 z-10 transition-transform hover:scale-150 {m.kind === 'chapter' ? 'w-1.5 h-3.5 bg-accent' : 'w-2 h-2 bg-marker'}"
              style="left: {pct}%"
            ></button>
          {/each}
        {/if}
      </div>
      <input
        type="range"
        min="0"
        max={duration || 1}
        step="0.1"
        value={currentTime}
        oninput={onSeekInput}
        aria-label="Seek timeline"
        class="absolute inset-0 w-full h-full opacity-0 cursor-pointer"
      />
    </div>

    <div class="flex items-center justify-between gap-2 text-white">
      <div class="flex items-center gap-2.5 min-w-0">
        <button
          type="button"
          onclick={togglePlay}
          class="px-2 py-1 bg-white/10 hover:bg-accent hover:text-bg-primary text-xs font-bold font-mono transition-colors"
          title="Play / Pause (Space)"
        >{playing ? "PAUSE" : "PLAY"}</button>

        <span class="text-xs font-semibold font-mono tabular-nums text-white/90 whitespace-nowrap">
          {formatTimestamp(Math.round(currentTime * 1000))} / {formatTimestamp(Math.round(duration * 1000))}
        </span>

        <div class="hidden sm:flex items-center gap-1.5">
          <button
            type="button"
            onclick={toggleMute}
            class="text-[11px] font-semibold font-mono text-white/75 hover:text-accent transition-colors"
            title="Mute (M)"
          >{muted || volume === 0 ? "MUTE" : "VOL"}</button>
          <input
            type="range"
            min="0"
            max="1"
            step="0.05"
            value={muted ? 0 : volume}
            oninput={onVolumeInput}
            aria-label="Volume"
            class="w-16 accent-accent cursor-pointer"
          />
        </div>
      </div>

      <div class="flex items-center gap-2 shrink-0">
        <button
          type="button"
          onclick={cycleRate}
          class="px-1.5 py-0.5 bg-white/10 hover:bg-white/20 text-[11px] font-semibold font-mono tabular-nums transition-colors"
          title="Playback speed"
        >{playbackRate}x</button>

        {#if hlsLevels.length > 1}
          <select
            value={selectedLevel}
            onchange={(e) => setQuality(parseInt((e.target as HTMLSelectElement).value, 10))}
            aria-label="Stream quality"
            class="bg-black/80 border border-white/20 px-1.5 py-0.5 text-[11px] font-semibold font-mono text-white focus:border-accent focus:outline-none"
          >
            <option value={-1}>AUTO{activeLevel >= 0 && hlsLevels[activeLevel] ? ` (${hlsLevels[activeLevel].label})` : ""}</option>
            {#each hlsLevels as lvl}
              <option value={lvl.index}>{lvl.label}</option>
            {/each}
          </select>
        {/if}

        <button
          type="button"
          onclick={toggleFullscreen}
          class="px-1.5 py-0.5 bg-white/10 hover:bg-accent hover:text-bg-primary text-[11px] font-semibold font-mono transition-colors"
          title="Fullscreen (F)"
        >{isFullscreen ? "EXIT" : "FULL"}</button>
      </div>
    </div>
  </div>
</div>

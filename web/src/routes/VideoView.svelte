<script lang="ts">
  import { onMount } from "svelte";
  import { api, apiPost, apiPatch, apiPut, apiDelete } from "../lib/api";
  import { user as currentUser, isDemo } from "../lib/stores/auth";
  import { navigate } from "../lib/stores/router";
  import { ws } from "../lib/ws";
  import Player360, { type VideoMarker } from "../lib/components/Player360.svelte";
  import { formatTimestamp, formatDuration, formatFileSize, formatRelativeTime, initials } from "../lib/utils/format";

  let { slug, videoId }: { slug: string; videoId: string } = $props();

  interface Video {
    id: string;
    band_id: string;
    uploaded_by?: string;
    title: string;
    description?: string;
    source_key?: string;
    projection: string;
    status: string;
    duration_ms: number;
    width: number;
    height: number;
    fps: number;
    total_size: number;
    has_poster: boolean;
    set_id?: string;
    track_id?: string;
    recorded_at?: string;
    created_at: string;
    uploader?: { id: string; display_name: string; email: string };
    set_name?: string;
    track_title?: string;
  }

  interface SetItem {
    id: string;
    position: number;
    song_id?: string;
    song_name?: string;
    custom_name?: string;
    start_ms?: number | null;
    end_ms?: number | null;
  }

  interface VideoComment {
    id: string;
    video_id: string;
    user_id?: string;
    parent_id?: string | null;
    body: string;
    timestamp_ms?: number | null;
    yaw_deg?: number | null;
    pitch_deg?: number | null;
    fov_deg?: number | null;
    created_at: string;
    user?: { id: string; display_name: string; email: string; avatar_url?: string };
    replies?: VideoComment[];
  }

  interface SetOption {
    id: string;
    name: string;
    set_type: string;
  }

  interface TrackOption {
    id: string;
    title: string;
  }

  let video = $state<Video | null>(null);
  let setItems = $state<SetItem[]>([]);
  let comments = $state<VideoComment[]>([]);
  let sets = $state<SetOption[]>([]);
  let tracks = $state<TrackOption[]>([]);
  let loading = $state(true);
  let error = $state("");

  // Player ref & current position
  let player = $state<ReturnType<typeof Player360> | null>(null);
  let currentMs = $state(0);
  let currentYaw = $state(0);
  let currentPitch = $state(0);
  let currentFov = $state(90);

  // Comment composer
  let newComment = $state("");
  let pinTimestamp = $state(true);
  let pinAngle = $state(true);
  let postingComment = $state(false);
  let replyingTo = $state<string | null>(null);
  let replyBody = $state("");
  let editingCommentId = $state<string | null>(null);
  let editCommentBody = $state("");

  // Metadata edit
  let editingMeta = $state(false);
  let editTitle = $state("");
  let editDesc = $state("");
  let editSetId = $state("");
  let editTrackId = $state("");
  let savingMeta = $state(false);
  let confirmingDelete = $state(false);
  let deleting = $state(false);

  const hlsSrc = $derived(`/api/bands/${slug}/videos/${videoId}/hls/master.m3u8`);
  const posterSrc = $derived(video?.has_poster ? `/api/bands/${slug}/videos/${videoId}/hls/poster.jpg` : "");

  const markers = $derived<VideoMarker[]>([
    ...setItems
      .filter((it) => it.start_ms != null)
      .map((it) => ({
        id: `ch-${it.id}`,
        timestamp_ms: it.start_ms!,
        label: it.song_name || it.custom_name || `song ${it.position + 1}`,
        kind: "chapter" as const,
      })),
    ...comments
      .filter((c) => c.timestamp_ms != null)
      .map((c) => ({
        id: `cm-${c.id}`,
        timestamp_ms: c.timestamp_ms!,
        label: `${c.user?.display_name || c.user?.email || "member"}: ${c.body}`,
        kind: "comment" as const,
        yaw_deg: c.yaw_deg,
        pitch_deg: c.pitch_deg,
        fov_deg: c.fov_deg,
      })),
  ]);

  const chapterItems = $derived(setItems.filter((it) => it.start_ms != null));

  async function loadAll() {
    loading = true;
    error = "";
    try {
      const [detail, cmts, setsRes, tracksRes] = await Promise.all([
        api<{ video: Video; set_items: SetItem[] }>(`/api/bands/${slug}/videos/${videoId}`),
        api<VideoComment[]>(`/api/videos/${videoId}/comments`),
        api<SetOption[]>(`/api/bands/${slug}/sets`).catch(() => []),
        api<TrackOption[]>(`/api/bands/${slug}/tracks`).catch(() => []),
      ]);
      video = detail.video;
      setItems = detail.set_items || [];
      comments = cmts || [];
      sets = setsRes || [];
      tracks = tracksRes || [];
    } catch (e: any) {
      error = e?.message || "Video not found";
    } finally {
      loading = false;
    }
  }

  async function refreshComments() {
    comments = await api<VideoComment[]>(`/api/videos/${videoId}/comments`);
  }

  onMount(() => {
    loadAll();
  });

  $effect(() => {
    if (video) {
      ws.subscribe(`video:${video.id}`);
      const off = ws.on("video_comment.new", () => refreshComments());
      return () => {
        ws.unsubscribe(`video:${video!.id}`);
        off();
      };
    }
  });

  function startEditMeta() {
    if (!video) return;
    editTitle = video.title;
    editDesc = video.description || "";
    editSetId = video.set_id || "";
    editTrackId = video.track_id || "";
    editingMeta = true;
  }

  async function saveMeta() {
    if (!video || !editTitle.trim()) return;
    savingMeta = true;
    try {
      const payload: Record<string, any> = {
        title: editTitle.trim(),
        description: editDesc,
      };
      if (editSetId) {
        payload.set_id = editSetId;
      } else {
        payload.clear_set = true;
      }
      if (editTrackId) {
        payload.track_id = editTrackId;
      } else {
        payload.clear_track = true;
      }
      await apiPatch(`/api/bands/${slug}/videos/${videoId}`, payload);
      editingMeta = false;
      await loadAll();
    } finally {
      savingMeta = false;
    }
  }

  async function deleteVideo() {
    deleting = true;
    try {
      await apiDelete(`/api/bands/${slug}/videos/${videoId}`);
      navigate(`/band/${slug}/videos`);
    } finally {
      deleting = false;
    }
  }

  async function submitComment() {
    if (!newComment.trim() || postingComment) return;
    postingComment = true;
    try {
      const view = player?.getCurrentView();
      const body: Record<string, any> = { body: newComment.trim() };
      if (pinTimestamp) {
        body.timestamp_ms = view?.ms ?? currentMs;
      }
      if (pinAngle && video?.projection === "equirect360") {
        body.yaw_deg = view?.yawDeg ?? currentYaw;
        body.pitch_deg = view?.pitchDeg ?? currentPitch;
        body.fov_deg = view?.fovDeg ?? currentFov;
      }
      await apiPost(`/api/videos/${videoId}/comments`, body);
      newComment = "";
      await refreshComments();
    } finally {
      postingComment = false;
    }
  }

  async function submitReply() {
    if (!replyingTo || !replyBody.trim()) return;
    await apiPost(`/api/videos/${videoId}/comments`, {
      body: replyBody.trim(),
      parent_id: replyingTo,
    });
    replyingTo = null;
    replyBody = "";
    await refreshComments();
  }

  async function saveCommentEdit() {
    if (!editingCommentId || !editCommentBody.trim()) return;
    await apiPut(`/api/video-comments/${editingCommentId}`, { body: editCommentBody.trim() });
    editingCommentId = null;
    editCommentBody = "";
    await refreshComments();
  }

  async function deleteComment(id: string) {
    await apiDelete(`/api/video-comments/${id}`);
    await refreshComments();
  }

  function jumpTo(ms: number, yawDeg?: number | null, pitchDeg?: number | null, fovDeg?: number | null) {
    player?.seekTo(ms, yawDeg, pitchDeg, fovDeg);
  }
</script>

<div class="space-y-4">
  <!-- Breadcrumb -->
  <div class="flex items-center justify-between gap-3">
    <button
      onclick={() => navigate(`/band/${slug}/videos`)}
      class="label-sm text-text-muted hover:text-accent transition-colors"
    >&lsaquo; back to videos</button>
    {#if video}
      <div class="flex items-center gap-3">
        {#if !$isDemo}
          <button
            onclick={startEditMeta}
            class="label-sm text-text-muted hover:text-accent transition-colors"
          >edit</button>
          {#if !confirmingDelete}
            <button
              onclick={() => (confirmingDelete = true)}
              class="label-sm text-danger/70 hover:text-danger transition-colors"
            >delete</button>
          {:else}
            <button
              onclick={deleteVideo}
              disabled={deleting}
              class="px-2 py-0.5 bg-danger text-bg-primary label-sm font-bold"
            >{deleting ? "..." : "confirm delete"}</button>
            <button
              onclick={() => (confirmingDelete = false)}
              class="label-sm text-text-muted hover:text-text-secondary"
            >cancel</button>
          {/if}
        {/if}
      </div>
    {/if}
  </div>

  {#if loading}
    <div class="sys-panel p-8 text-center">
      <div class="label text-text-muted animate-pulse font-mono">LOADING VIDEO…</div>
    </div>
  {:else if error || !video}
    <div class="sys-empty">
      <div class="sys-empty-code">VID // 404</div>
      <div class="sys-empty-title text-text-primary mt-3">Video Not Found</div>
      <p class="sys-empty-copy mt-2">{error}</p>
    </div>
  {:else}
    <!-- Player -->
    <Player360
      bind:this={player}
      src={hlsSrc}
      poster={posterSrc}
      projection={video.projection}
      {markers}
      onTimeUpdate={(ms) => (currentMs = ms)}
      onViewChange={(y, p, f) => { currentYaw = y; currentPitch = p; currentFov = f; }}
    />

    <!-- Metadata / Edit Panel -->
    <div class="sys-panel p-4 space-y-3">
      {#if editingMeta}
        <form onsubmit={(e) => { e.preventDefault(); saveMeta(); }} class="space-y-3">
          <div>
            <label class="label-sm text-text-muted block mb-1" for="vid-title">title</label>
            <input
              id="vid-title"
              type="text"
              bind:value={editTitle}
              class="w-full bg-bg-primary border border-border px-3 py-2 text-sm font-semibold text-text-primary focus:outline-none focus:border-accent"
            />
          </div>
          <div>
            <label class="label-sm text-text-muted block mb-1" for="vid-desc">notes / description</label>
            <textarea
              id="vid-desc"
              rows="2"
              bind:value={editDesc}
              class="w-full bg-bg-primary border border-border px-3 py-2 text-sm font-semibold text-text-primary focus:outline-none focus:border-accent"
            ></textarea>
          </div>
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <label class="label-sm text-text-muted block mb-1" for="vid-set">linked set (song chapters)</label>
              <select
                id="vid-set"
                bind:value={editSetId}
                class="w-full bg-bg-primary border border-border px-3 py-2 text-sm font-semibold text-text-primary focus:outline-none focus:border-accent"
              >
                <option value="">— none —</option>
                {#each sets as s}
                  <option value={s.id}>{s.name} ({s.set_type})</option>
                {/each}
              </select>
            </div>
            <div>
              <label class="label-sm text-text-muted block mb-1" for="vid-track">linked audio track</label>
              <select
                id="vid-track"
                bind:value={editTrackId}
                class="w-full bg-bg-primary border border-border px-3 py-2 text-sm font-semibold text-text-primary focus:outline-none focus:border-accent"
              >
                <option value="">— none —</option>
                {#each tracks as t}
                  <option value={t.id}>{t.title}</option>
                {/each}
              </select>
            </div>
          </div>
          <div class="flex items-center gap-3">
            <button
              type="submit"
              disabled={savingMeta || !editTitle.trim()}
              class="px-4 py-1.5 bg-accent hover:bg-accent-hover disabled:opacity-50 text-bg-primary label-sm font-bold"
            >{savingMeta ? "..." : "save"}</button>
            <button
              type="button"
              onclick={() => (editingMeta = false)}
              class="label-sm text-text-muted hover:text-text-secondary"
            >cancel</button>
          </div>
        </form>
      {:else}
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div class="min-w-0">
            <div class="flex items-center gap-2">
              {#if video.projection === "equirect360"}
                <span class="px-1.5 py-0.5 bg-accent/15 border border-accent/40 text-accent text-[10px] font-bold tracking-widest font-mono">360°</span>
              {/if}
              <h1 class="text-lg font-bold tracking-wider font-display text-text-primary truncate">{video.title}</h1>
            </div>
            {#if video.description}
              <p class="text-sm font-semibold text-text-secondary mt-1.5 whitespace-pre-wrap">{video.description}</p>
            {/if}
          </div>
          <div class="flex flex-wrap items-center gap-3 text-xs font-semibold font-mono text-text-muted tabular-nums">
            {#if video.duration_ms > 0}
              <span>{formatDuration(video.duration_ms)}</span>
            {/if}
            {#if video.width > 0 && video.height > 0}
              <span>{video.width}×{video.height}</span>
            {/if}
            {#if video.total_size > 0}
              <span>{formatFileSize(video.total_size)}</span>
            {/if}
            <span>{formatRelativeTime(video.recorded_at || video.created_at)}</span>
          </div>
        </div>

        {#if video.set_id || video.track_id}
          <div class="flex flex-wrap items-center gap-3 pt-2 border-t border-border/40">
            {#if video.set_id}
              <button
                onclick={() => navigate(`/band/${slug}/set/${video!.set_id}`)}
                class="px-2.5 py-1 bg-bg-primary border border-border hover:border-accent label-sm text-text-secondary hover:text-accent transition-colors"
              >SET: {video.set_name || "view set"} &rsaquo;</button>
            {/if}
            {#if video.track_id}
              <button
                onclick={() => navigate(`/band/${slug}/track/${video!.track_id}`)}
                class="px-2.5 py-1 bg-bg-primary border border-border hover:border-accent label-sm text-text-secondary hover:text-accent transition-colors"
              >TRACK: {video.track_title || "view track"} &rsaquo;</button>
            {/if}
          </div>
        {/if}

        {#if chapterItems.length > 0}
          <div class="pt-2 border-t border-border/40">
            <div class="label-sm text-text-muted mb-2">set chapters</div>
            <div class="flex flex-wrap gap-1.5">
              {#each chapterItems as ch}
                <button
                  onclick={() => jumpTo(ch.start_ms!)}
                  class="px-2.5 py-1 bg-bg-primary border border-border hover:border-accent text-xs font-semibold text-text-primary hover:text-accent transition-colors flex items-center gap-1.5"
                >
                  <span class="font-mono text-accent tabular-nums">{formatTimestamp(ch.start_ms!)}</span>
                  <span>{ch.song_name || ch.custom_name || `song ${ch.position + 1}`}</span>
                </button>
              {/each}
            </div>
          </div>
        {/if}
      {/if}
    </div>

    <!-- Timestamped Comments -->
    <div class="sys-panel">
      <div class="px-4 py-3 border-b border-border/50 flex items-center justify-between">
        <span class="label text-text-muted">comments ({comments.length})</span>
        {#if video.projection === "equirect360"}
          <span class="text-xs font-semibold text-text-muted/70 hidden sm:inline">drag to look · scroll/pinch to zoom · R to center</span>
        {/if}
      </div>

      {#if !$isDemo}
        <form onsubmit={(e) => { e.preventDefault(); submitComment(); }} class="p-4 border-b border-border/50 space-y-2.5">
          <div class="flex gap-2">
            <input
              type="text"
              bind:value={newComment}
              placeholder="leave a note on this moment..."
              class="flex-1 min-w-0 bg-bg-primary border border-border px-3 py-2 text-sm font-semibold text-text-primary placeholder:text-text-muted focus:outline-none focus:border-accent"
            />
            <button
              type="submit"
              disabled={postingComment || !newComment.trim()}
              class="px-4 py-2 bg-accent hover:bg-accent-hover disabled:opacity-50 text-bg-primary label-sm font-bold shrink-0"
            >{postingComment ? "..." : "post"}</button>
          </div>
          <div class="flex flex-wrap items-center gap-4 text-xs font-semibold text-text-muted">
            <label class="flex items-center gap-1.5 cursor-pointer">
              <input type="checkbox" bind:checked={pinTimestamp} class="accent-accent" />
              <span>pin timestamp <span class="font-mono text-marker tabular-nums">@{formatTimestamp(currentMs)}</span></span>
            </label>
            {#if video.projection === "equirect360"}
              <label class="flex items-center gap-1.5 cursor-pointer">
                <input type="checkbox" bind:checked={pinAngle} class="accent-accent" />
                <span>pin 360° view <span class="font-mono text-accent tabular-nums">({currentYaw >= 0 ? "+" : ""}{currentYaw}°, {currentPitch >= 0 ? "+" : ""}{currentPitch}°, {currentFov}° FOV)</span></span>
              </label>
            {/if}
          </div>
        </form>
      {/if}

      {#if comments.length === 0}
        <div class="px-4 py-6 text-center text-xs font-semibold text-text-muted">
          No comments yet — scrub to a moment, aim the camera, and leave a note.
        </div>
      {:else}
        <div class="divide-y divide-border/50">
          {#each comments as comment (comment.id)}
            <div class="p-4 hover:bg-bg-surface/40 transition-colors">
              <div class="flex gap-3">
                <div class="w-7 h-7 bg-accent/15 text-accent text-[10px] flex items-center justify-center font-bold mt-0.5 shrink-0 tracking-wider">
                  {initials(comment.user?.display_name || comment.user?.email || "")}
                </div>
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-2.5">
                    <span class="text-sm font-semibold text-text-primary">
                      {comment.user?.display_name || comment.user?.email || "member"}
                    </span>
                    {#if comment.timestamp_ms != null}
                      <button
                        onclick={() => jumpTo(comment.timestamp_ms!, comment.yaw_deg, comment.pitch_deg, comment.fov_deg)}
                        class="label-sm text-marker hover:text-marker-hover font-mono tabular-nums transition-colors"
                      >
                        @{formatTimestamp(comment.timestamp_ms)}{#if comment.yaw_deg != null} · {Math.round(comment.yaw_deg)}°{/if}
                      </button>
                    {:else if comment.yaw_deg != null}
                      <button
                        onclick={() => jumpTo(currentMs, comment.yaw_deg, comment.pitch_deg, comment.fov_deg)}
                        class="label-sm text-accent hover:text-accent-hover font-mono tabular-nums transition-colors"
                      >
                        view {Math.round(comment.yaw_deg)}°
                      </button>
                    {/if}
                    <span class="text-xs font-semibold text-text-muted/60">{formatRelativeTime(comment.created_at)}</span>
                  </div>

                  {#if editingCommentId === comment.id}
                    <form onsubmit={(e) => { e.preventDefault(); saveCommentEdit(); }} class="mt-2 flex gap-2">
                      <input
                        type="text"
                        bind:value={editCommentBody}
                        class="flex-1 bg-bg-primary border border-border px-2.5 py-1.5 text-sm font-semibold text-text-primary focus:outline-none focus:border-accent"
                      />
                      <button type="submit" class="px-3 py-1 bg-accent text-bg-primary label-sm font-bold">save</button>
                      <button type="button" onclick={() => (editingCommentId = null)} class="label-sm text-text-muted">cancel</button>
                    </form>
                  {:else}
                    <p class="text-sm font-semibold text-text-secondary mt-1 whitespace-pre-wrap">{comment.body}</p>
                  {/if}

                  {#if !$isDemo}
                    <div class="flex items-center gap-3 mt-1.5">
                      <button
                        onclick={() => { replyingTo = comment.id; replyBody = ""; }}
                        class="text-xs font-semibold text-text-muted hover:text-accent transition-colors"
                      >reply</button>
                      {#if comment.user_id === $currentUser?.id}
                        <button
                          onclick={() => { editingCommentId = comment.id; editCommentBody = comment.body; }}
                          class="text-xs font-semibold text-text-muted hover:text-accent transition-colors"
                        >edit</button>
                      {/if}
                      {#if comment.user_id === $currentUser?.id || $currentUser?.is_admin}
                        <button
                          onclick={() => deleteComment(comment.id)}
                          class="text-xs font-semibold text-danger/70 hover:text-danger transition-colors"
                        >delete</button>
                      {/if}
                    </div>
                  {/if}

                  {#if comment.replies && comment.replies.length > 0}
                    <div class="mt-3 pl-3 border-l border-border space-y-2.5">
                      {#each comment.replies as reply (reply.id)}
                        <div class="text-sm">
                          <div class="flex items-center gap-2">
                            <span class="text-xs font-bold text-text-primary">{reply.user?.display_name || reply.user?.email || "member"}</span>
                            <span class="text-xs font-semibold text-text-muted/60">{formatRelativeTime(reply.created_at)}</span>
                            {#if reply.user_id === $currentUser?.id || $currentUser?.is_admin}
                              <button
                                onclick={() => deleteComment(reply.id)}
                                class="text-xs font-semibold text-danger/60 hover:text-danger ml-auto"
                              >delete</button>
                            {/if}
                          </div>
                          <p class="text-xs font-semibold text-text-secondary mt-0.5 whitespace-pre-wrap">{reply.body}</p>
                        </div>
                      {/each}
                    </div>
                  {/if}

                  {#if replyingTo === comment.id}
                    <form onsubmit={(e) => { e.preventDefault(); submitReply(); }} class="mt-2.5 flex gap-2">
                      <input
                        type="text"
                        bind:value={replyBody}
                        placeholder="write a reply..."
                        class="flex-1 bg-bg-primary border border-border px-2.5 py-1.5 text-xs font-semibold text-text-primary focus:outline-none focus:border-accent"
                      />
                      <button type="submit" disabled={!replyBody.trim()} class="px-3 py-1 bg-accent disabled:opacity-50 text-bg-primary label-sm font-bold">reply</button>
                      <button type="button" onclick={() => (replyingTo = null)} class="label-sm text-text-muted">cancel</button>
                    </form>
                  {/if}
                </div>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </div>
  {/if}
</div>

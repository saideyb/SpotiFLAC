import { useEffect, useMemo, useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Checkbox } from "@/components/ui/checkbox";
import { Spinner } from "@/components/ui/spinner";
import { Search, Download, X, FolderOpen, CheckCircle2, AlertCircle, Music2 } from "lucide-react";
import {
    ResolveSoundCloud,
    DownloadSoundCloudTrack,
    DownloadSoundCloudPlaylist,
    SelectFolder,
    OpenFolder,
} from "../../wailsjs/go/main/App";
import { EventsOn, EventsOff } from "../../wailsjs/runtime/runtime";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { getSettings } from "@/lib/settings";

type ResolvedKind = "track" | "playlist";

interface SCTrackView {
    id: number;
    title: string;
    artist: string;
    artwork_url: string;
    permalink: string;
    duration_ms: number;
    genre: string;
    release_date: string;
    streamable: boolean;
}

interface SCPlaylistView {
    id: number;
    title: string;
    creator: string;
    artwork_url: string;
    permalink: string;
    description: string;
    track_count: number;
    tracks: SCTrackView[];
}

interface ResolvedView {
    kind: ResolvedKind;
    track?: SCTrackView;
    playlist?: SCPlaylistView;
}

interface TrackProgress {
    percent: number;
    downloaded: number;
    total: number;
    status: "queued" | "downloading" | "done" | "error";
    error?: string;
    path?: string;
}

function formatDuration(ms: number): string {
    if (!ms) return "";
    const total = Math.round(ms / 1000);
    const m = Math.floor(total / 60);
    const s = total % 60;
    return `${m}:${s.toString().padStart(2, "0")}`;
}

function formatBytes(bytes: number): string {
    if (!bytes) return "";
    const units = ["B", "KB", "MB", "GB"];
    let size = bytes;
    let i = 0;
    while (size >= 1024 && i < units.length - 1) {
        size /= 1024;
        i++;
    }
    return `${size.toFixed(size < 10 ? 1 : 0)} ${units[i]}`;
}

export function SoundCloudPage() {
    const [url, setUrl] = useState("");
    const [resolving, setResolving] = useState(false);
    const [resolved, setResolved] = useState<ResolvedView | null>(null);
    const [outputDir, setOutputDir] = useState<string>(() => getSettings()?.downloadPath || "");
    const [useSubfolder, setUseSubfolder] = useState(true);
    const [downloading, setDownloading] = useState(false);
    const [progressByTrack, setProgressByTrack] = useState<Record<string, TrackProgress>>({});
    const [activeTrackId, setActiveTrackId] = useState<string | null>(null);
    const downloadingRef = useRef(false);

    useEffect(() => {
        const handleProgress = (data: any) => {
            if (!data?.track_id) return;
            setProgressByTrack((prev) => ({
                ...prev,
                [String(data.track_id)]: {
                    ...(prev[String(data.track_id)] || { status: "downloading", percent: 0, downloaded: 0, total: 0 }),
                    status: "downloading",
                    percent: Number(data.percent) || 0,
                    downloaded: Number(data.downloaded) || 0,
                    total: Number(data.total) || 0,
                },
            }));
        };

        const handleDone = (data: any) => {
            if (!data?.track_id) return;
            setProgressByTrack((prev) => {
                const prior = prev[String(data.track_id)] || { status: "downloading", percent: 0, downloaded: 0, total: 0 };
                if (data.error) {
                    return {
                        ...prev,
                        [String(data.track_id)]: { ...prior, status: "error", error: String(data.error) },
                    };
                }
                return {
                    ...prev,
                    [String(data.track_id)]: { ...prior, status: "done", percent: 100, path: String(data.path || "") },
                };
            });
        };

        const handlePlaylistTrackStart = (data: any) => {
            if (!data?.track_id) return;
            setActiveTrackId(String(data.track_id));
            setProgressByTrack((prev) => ({
                ...prev,
                [String(data.track_id)]: { status: "downloading", percent: 0, downloaded: 0, total: 0 },
            }));
        };

        EventsOn("sc:progress", handleProgress);
        EventsOn("sc:track-done", handleDone);
        EventsOn("sc:playlist-track-start", handlePlaylistTrackStart);
        return () => {
            EventsOff("sc:progress");
            EventsOff("sc:track-done");
            EventsOff("sc:playlist-track-start");
        };
    }, []);

    const handleResolve = async () => {
        const trimmed = url.trim();
        if (!trimmed) {
            toast.error("Paste a SoundCloud URL first");
            return;
        }
        if (!trimmed.includes("soundcloud.com")) {
            toast.error("Not a SoundCloud URL");
            return;
        }
        setResolving(true);
        setResolved(null);
        setProgressByTrack({});
        try {
            const res = await ResolveSoundCloud(trimmed);
            const kind = (res as any).kind as ResolvedKind;
            if (kind !== "track" && kind !== "playlist") {
                toast.error(`Unsupported URL kind: ${kind}`);
                return;
            }
            setResolved({
                kind,
                track: (res as any).track,
                playlist: (res as any).playlist,
            });
        } catch (err: any) {
            console.error("SoundCloud resolve failed:", err);
            toast.error(`Failed to resolve: ${err?.message || err}`);
        } finally {
            setResolving(false);
        }
    };

    const handleSelectFolder = async () => {
        try {
            const folder = await SelectFolder(outputDir || "");
            if (folder) setOutputDir(folder);
        } catch (err) {
            console.error("Failed to select folder:", err);
        }
    };

    const handleDownloadTrack = async () => {
        if (!resolved?.track) return;
        if (!outputDir) {
            toast.error("Choose an output folder first");
            return;
        }
        if (downloadingRef.current) return;
        downloadingRef.current = true;
        setDownloading(true);
        const trackId = String(resolved.track.id);
        setActiveTrackId(trackId);
        setProgressByTrack({ [trackId]: { status: "downloading", percent: 0, downloaded: 0, total: 0 } });
        try {
            const res = await DownloadSoundCloudTrack({
                url: resolved.track.permalink || url.trim(),
                track_id: trackId,
                output_dir: outputDir,
            });
            if (!res.success) {
                toast.error(res.error || "Download failed");
            } else {
                toast.success("Downloaded");
            }
        } catch (err: any) {
            toast.error(`Download failed: ${err?.message || err}`);
        } finally {
            downloadingRef.current = false;
            setDownloading(false);
        }
    };

    const handleDownloadPlaylist = async () => {
        if (!resolved?.playlist) return;
        if (!outputDir) {
            toast.error("Choose an output folder first");
            return;
        }
        if (downloadingRef.current) return;
        downloadingRef.current = true;
        setDownloading(true);
        const initial: Record<string, TrackProgress> = {};
        for (const t of resolved.playlist.tracks) {
            initial[String(t.id)] = { status: "queued", percent: 0, downloaded: 0, total: 0 };
        }
        setProgressByTrack(initial);
        try {
            const res = await DownloadSoundCloudPlaylist({
                url: resolved.playlist.permalink || url.trim(),
                output_dir: outputDir,
                use_subfolder: useSubfolder,
            });
            if (res.error) {
                toast.error(res.error);
            } else {
                toast.success(`Playlist done: ${res.downloaded} downloaded${res.failed ? `, ${res.failed} failed` : ""}`);
            }
        } catch (err: any) {
            toast.error(`Playlist download failed: ${err?.message || err}`);
        } finally {
            downloadingRef.current = false;
            setDownloading(false);
            setActiveTrackId(null);
        }
    };

    const handleOpenOutput = async () => {
        if (!outputDir) return;
        try {
            await OpenFolder(outputDir);
        } catch (err) {
            console.error("Failed to open folder:", err);
        }
    };

    const overallStats = useMemo(() => {
        if (!resolved?.playlist) return null;
        let done = 0, failed = 0, total = resolved.playlist.tracks.length;
        for (const t of resolved.playlist.tracks) {
            const p = progressByTrack[String(t.id)];
            if (p?.status === "done") done++;
            else if (p?.status === "error") failed++;
        }
        return { done, failed, total };
    }, [progressByTrack, resolved]);

    return (
        <div className="space-y-4">
            <div className="space-y-2">
                <h1 className="text-2xl font-bold tracking-tight flex items-center gap-2">
                    <Music2 className="h-6 w-6" /> SoundCloud
                </h1>
                <p className="text-sm text-muted-foreground">
                    Paste a SoundCloud track or playlist URL. Audio is fetched directly from SoundCloud (MP3, lossy).
                </p>
            </div>

            <div className="rounded-lg border bg-card p-4 space-y-3">
                <Label>SoundCloud URL</Label>
                <div className="flex gap-2">
                    <Input
                        value={url}
                        onChange={(e) => setUrl(e.target.value)}
                        placeholder="https://soundcloud.com/artist/track-or-playlist"
                        onKeyDown={(e) => {
                            if (e.key === "Enter" && !resolving) handleResolve();
                        }}
                        autoFocus
                    />
                    <Button onClick={handleResolve} disabled={resolving || !url.trim()}>
                        {resolving ? <Spinner className="h-4 w-4" /> : <Search className="h-4 w-4" />}
                        {resolving ? "Resolving..." : "Fetch"}
                    </Button>
                </div>

                <div className="space-y-2 pt-1">
                    <Label>Output folder</Label>
                    <div className="flex gap-2">
                        <Input
                            value={outputDir}
                            onChange={(e) => setOutputDir(e.target.value)}
                            placeholder="Choose where to save downloads"
                            readOnly
                            className="flex-1"
                        />
                        <Button variant="outline" onClick={handleSelectFolder}>
                            <FolderOpen className="h-4 w-4" />
                            Browse
                        </Button>
                        {outputDir && (
                            <Button variant="ghost" onClick={handleOpenOutput} title="Open folder">
                                <FolderOpen className="h-4 w-4" />
                            </Button>
                        )}
                    </div>
                </div>
            </div>

            {resolved?.track && (
                <TrackCard
                    track={resolved.track}
                    progress={progressByTrack[String(resolved.track.id)]}
                    downloading={downloading}
                    onDownload={handleDownloadTrack}
                />
            )}

            {resolved?.playlist && (
                <div className="space-y-3">
                    <PlaylistHeader
                        playlist={resolved.playlist}
                        downloading={downloading}
                        useSubfolder={useSubfolder}
                        onUseSubfolderChange={setUseSubfolder}
                        onDownload={handleDownloadPlaylist}
                        stats={overallStats}
                    />
                    <div className="rounded-lg border bg-card divide-y max-h-[60vh] overflow-y-auto">
                        {resolved.playlist.tracks.map((t, i) => (
                            <PlaylistTrackRow
                                key={t.id}
                                index={i + 1}
                                track={t}
                                progress={progressByTrack[String(t.id)]}
                                isActive={activeTrackId === String(t.id)}
                            />
                        ))}
                    </div>
                </div>
            )}
        </div>
    );
}

function TrackCard({
    track,
    progress,
    downloading,
    onDownload,
}: {
    track: SCTrackView;
    progress?: TrackProgress;
    downloading: boolean;
    onDownload: () => void;
}) {
    return (
        <div className="rounded-lg border bg-card p-4 flex gap-4">
            {track.artwork_url ? (
                <img
                    src={track.artwork_url}
                    alt={track.title}
                    className="h-32 w-32 rounded-md object-cover bg-muted shrink-0"
                />
            ) : (
                <div className="h-32 w-32 rounded-md bg-muted flex items-center justify-center shrink-0">
                    <Music2 className="h-8 w-8 text-muted-foreground" />
                </div>
            )}
            <div className="flex-1 min-w-0 space-y-2">
                <div>
                    <h2 className="text-lg font-semibold truncate">{track.title}</h2>
                    <p className="text-sm text-muted-foreground truncate">{track.artist}</p>
                </div>
                <div className="text-xs text-muted-foreground space-x-3">
                    {track.duration_ms > 0 && <span>{formatDuration(track.duration_ms)}</span>}
                    {track.genre && <span>{track.genre}</span>}
                    {track.release_date && <span>{track.release_date}</span>}
                    {!track.streamable && <span className="text-destructive">Not streamable</span>}
                </div>
                <ProgressDisplay progress={progress} />
                <div className="flex gap-2 pt-1">
                    <Button onClick={onDownload} disabled={downloading || !track.streamable}>
                        {downloading ? <Spinner className="h-4 w-4" /> : <Download className="h-4 w-4" />}
                        {downloading ? "Downloading..." : "Download"}
                    </Button>
                </div>
            </div>
        </div>
    );
}

function PlaylistHeader({
    playlist,
    downloading,
    useSubfolder,
    onUseSubfolderChange,
    onDownload,
    stats,
}: {
    playlist: SCPlaylistView;
    downloading: boolean;
    useSubfolder: boolean;
    onUseSubfolderChange: (v: boolean) => void;
    onDownload: () => void;
    stats: { done: number; failed: number; total: number } | null;
}) {
    return (
        <div className="rounded-lg border bg-card p-4 flex gap-4">
            {playlist.artwork_url ? (
                <img
                    src={playlist.artwork_url}
                    alt={playlist.title}
                    className="h-32 w-32 rounded-md object-cover bg-muted shrink-0"
                />
            ) : (
                <div className="h-32 w-32 rounded-md bg-muted flex items-center justify-center shrink-0">
                    <Music2 className="h-8 w-8 text-muted-foreground" />
                </div>
            )}
            <div className="flex-1 min-w-0 space-y-2">
                <div>
                    <h2 className="text-lg font-semibold truncate">{playlist.title}</h2>
                    <p className="text-sm text-muted-foreground truncate">
                        {playlist.creator} · {playlist.tracks.length} tracks
                    </p>
                </div>
                {stats && (stats.done > 0 || stats.failed > 0) && (
                    <p className="text-xs text-muted-foreground">
                        {stats.done} done · {stats.failed} failed · {stats.total - stats.done - stats.failed} remaining
                    </p>
                )}
                <label className="flex items-center gap-2 text-sm">
                    <Checkbox
                        checked={useSubfolder}
                        onCheckedChange={(checked) => onUseSubfolderChange(checked === true)}
                    />
                    <span>Save into a subfolder named after the playlist</span>
                </label>
                <div className="flex gap-2 pt-1">
                    <Button onClick={onDownload} disabled={downloading || playlist.tracks.length === 0}>
                        {downloading ? <Spinner className="h-4 w-4" /> : <Download className="h-4 w-4" />}
                        {downloading ? "Downloading..." : `Download ${playlist.tracks.length} tracks`}
                    </Button>
                </div>
            </div>
        </div>
    );
}

function PlaylistTrackRow({
    index,
    track,
    progress,
    isActive,
}: {
    index: number;
    track: SCTrackView;
    progress?: TrackProgress;
    isActive: boolean;
}) {
    return (
        <div className={`p-3 flex gap-3 items-center ${isActive ? "bg-muted/50" : ""}`}>
            <div className="text-xs text-muted-foreground w-8 text-right tabular-nums shrink-0">{index}</div>
            {track.artwork_url ? (
                <img src={track.artwork_url} alt="" className="h-10 w-10 rounded object-cover bg-muted shrink-0" />
            ) : (
                <div className="h-10 w-10 rounded bg-muted shrink-0" />
            )}
            <div className="flex-1 min-w-0">
                <p className="text-sm font-medium truncate">{track.title}</p>
                <p className="text-xs text-muted-foreground truncate">{track.artist}</p>
                {progress && progress.status === "downloading" && (
                    <div className="mt-1 h-1 bg-muted rounded-full overflow-hidden">
                        <div
                            className="h-full bg-primary transition-all"
                            style={{ width: `${Math.min(100, progress.percent || 0)}%` }}
                        />
                    </div>
                )}
                {progress?.status === "error" && (
                    <p className="text-xs text-destructive truncate">{progress.error}</p>
                )}
            </div>
            <div className="shrink-0">
                {progress?.status === "done" && <CheckCircle2 className="h-4 w-4 text-green-500" />}
                {progress?.status === "error" && <AlertCircle className="h-4 w-4 text-destructive" />}
                {progress?.status === "downloading" && <Spinner className="h-4 w-4" />}
                {progress?.status === "queued" && <X className="h-4 w-4 text-muted-foreground opacity-30" />}
            </div>
        </div>
    );
}

function ProgressDisplay({ progress }: { progress?: TrackProgress }) {
    if (!progress) return null;
    if (progress.status === "done") {
        return (
            <div className="flex items-center gap-2 text-sm text-green-600">
                <CheckCircle2 className="h-4 w-4" />
                <span>Saved</span>
            </div>
        );
    }
    if (progress.status === "error") {
        return (
            <div className="flex items-center gap-2 text-sm text-destructive">
                <AlertCircle className="h-4 w-4" />
                <span className="truncate">{progress.error}</span>
            </div>
        );
    }
    if (progress.status === "downloading") {
        return (
            <div className="space-y-1">
                <div className="h-2 w-full bg-muted rounded-full overflow-hidden">
                    <div
                        className="h-full bg-primary transition-all"
                        style={{ width: `${Math.min(100, progress.percent || 0)}%` }}
                    />
                </div>
                <div className="text-xs text-muted-foreground tabular-nums">
                    {progress.total > 0
                        ? `${formatBytes(progress.downloaded)} / ${formatBytes(progress.total)} (${progress.percent.toFixed(0)}%)`
                        : `${formatBytes(progress.downloaded)} downloaded`}
                </div>
            </div>
        );
    }
    return null;
}

# Handoff Protocol

This describes version 1 of the `playbackHandoff` extension, for developers who want to add handoff to their client.

## Concepts

- A **device** is one installation of a client. It is identified by `deviceId`.
- A device has at most one **playback**: queue, current index, position and state.
- An **epoch** identifies one playback on one device. SubOver creates it when a playback starts or moves. Every later write must include it. A write with an old epoch is rejected.
- Only `claimPlayback` moves a playback. Starting music on one device never affects another.

## Detection

Call `getOpenSubsonicExtensions` with `f=json`. If the list contains `playbackHandoff`, use this protocol. If not, behave as with any other server.

## Common rules

Endpoints are under `/rest/` and accept GET or form-encoded POST. Use POST for queues, because long URLs can be rejected. Each request needs:

| Parameter | Required | Meaning |
|---|---|---|
| normal auth parameters | yes | `u` with `t` and `s`, or `u` with `p`, or `apiKey` without `u` |
| `v`, `c` | yes | as for every Subsonic request |
| `f` | yes | must be `json` |
| `deviceId` | yes | 1 to 64 characters from `A-Z a-z 0-9 . _ -`; a UUID is a good choice |
| `deviceName`, `deviceType` | no | shown to the user on other devices; at most 64 characters |

Epochs are integers of about 1.8 × 10¹². Use a 64-bit type.

Errors use HTTP 200 with `"status": "failed"`, as in Subsonic.

| Code | Meaning |
|---|---|
| 0 | generic error, or a conflict if `playbackConflict` is present |
| 10 | missing or invalid parameter |
| 40, 44 | invalid credentials |
| 70 | the source device has no playback |

## Endpoints

### `savePlayQueueByIndex`

The standard endpoint with extra parameters. Without `deviceId` it goes to the server unchanged.

| Parameter | Required | Meaning |
|---|---|---|
| `id` | no | one per track, in order; no `id` ends the playback |
| `currentIndex` | if `id` is present | 0-based |
| `position` | no | milliseconds |
| `epoch` | no | **omit it to start a new playback**; include it to change the current one |

Without `position`, the position is kept if the current track is the same, and is 0 otherwise. When the same track restarts, send `position=0`.

The response contains `playbackSession`. Store its `epoch`. If the playback was ended, `playbackSession` is absent.

### `reportPlayback`

The standard endpoint with `deviceId` and `epoch`, both required here. Standard parameters: `mediaId`, `mediaType=song`, `positionMs`, `state` (`starting`, `playing`, `paused`, `stopped`), and optionally `playbackRate` and `ignoreScrobble`.

Send it on every state change and seek, and every `heartbeatMs` while playing. After a track change, call `savePlayQueueByIndex` first: a report for a track that is not current is ignored without an error.

`stopped` keeps the queue, so the playback can still be moved.

### `getPlaybackSessions`

Returns all playbacks of the user. Use it to fill a device picker, or poll it if event streams are not possible.

```json
{"subsonic-response": {
  "status": "ok", "version": "1.16.1", "type": "subover", "serverVersion": "v0.1.0", "openSubsonic": true,
  "playbackSessions": {
    "deviceId": "phone",
    "moved": {"epoch": 1798389893271, "toDeviceId": "laptop"},
    "heartbeatMs": 10000,
    "sessions": [{
      "deviceId": "laptop", "deviceName": "Laptop", "deviceType": "desktop", "online": true,
      "epoch": 1798389895300, "revision": 1798389899120,
      "state": "playing", "trackId": "abc", "currentIndex": 2, "queueLength": 40,
      "positionMs": 84210, "playbackRate": 1, "updatedAt": "2026-12-27T16:44:55Z"
    }]
  }}}
```

- `positionMs` is already correct for the moment of the response. Do not add time based on `updatedAt`, because client and server clocks can differ.
- `moved` describes the last playback that was taken from the calling device. It is absent if there was none, and it stays present afterwards. Always compare its `epoch` with yours.
- `sessions` includes the calling device. Use `getSong` to get the title of `trackId`.

### `claimPlayback`

Moves a playback to the calling device.

| Parameter | Required | Meaning |
|---|---|---|
| `fromDeviceId` | yes | device to take the playback from |
| `fromEpoch` | no | `epoch` of the playback the user picked, from `getPlaybackSessions` or an event; recommended |

With `fromEpoch`, the claim fails with a `playbackConflict` if the source device has started or lost a playback since then. Nothing moves in that case. Refresh the list and let the user pick again. Without it, the current playback of the source device is moved, whatever it is. Track changes within the same queue keep the epoch, so they don't cause a conflict.

The response contains `playbackSession` with the fields shown above, plus `entry`: the full queue as OpenSubsonic song objects. The queue and index can differ from the source if tracks were deleted from the library. Any playback the calling device already had is replaced.

The returned `state` tells you what to do: `starting` means begin playing at `positionMs`; `paused` means load the track there and stay paused.

If the call fails, nothing moved and the source device keeps playing. If the response was lost, call it again. If that returns code 70, or a conflict with your own ID as `movedToDeviceId`, the first call succeeded; claim with your own ID as `fromDeviceId` and without `fromEpoch` to get the playback with a new epoch. A restarted client can use the same method to continue its own earlier playback.

### `playbackEvents`

A Server-Sent Events stream. An open stream also marks the device as online.

```text
event: sessions
data: {"deviceId":"phone","moved":{...},"heartbeatMs":10000,"sessions":[...]}
```

The data is the same object as `playbackSessions` above. It is sent on connect and when a playback starts, moves, ends, or changes its queue or state, or when a device connects or disconnects. Heartbeats and seeks do not cause an event. Lines starting with `:` are keepalives, sent every 15 seconds.

The server closes the stream after one hour. Reconnect after any close, with increasing delay after failures. No event replay is needed, because each event contains the full state. If the response is not `text/event-stream`, it is a normal JSON error.

## Losing playback

A device must pause immediately and stop writing with its epoch in either case:

1. An event or `getPlaybackSessions` contains `moved.epoch` equal to the device's current epoch.
2. A write returns `playbackConflict` with `reason: "moved"`, and the request used the device's current epoch.

```json
{"status": "failed",
 "error": {"code": 0, "message": "playback epoch rejected: moved"},
 "playbackConflict": {"reason": "moved", "movedToDeviceId": "phone"}}
```

| `reason` | Action |
|---|---|
| `moved` | Pause. Clear the stored epoch. |
| `superseded` | Ignore. The write belonged to an earlier playback of this device. |
| `unknown` | SubOver lost its state. Keep playing, and call `savePlayQueueByIndex` without `epoch` and with the current `position` to register again. |

Ignore any conflict for a request whose epoch is no longer the current one. A conflict on `claimPlayback` is about the source device, so it never means that the calling device lost its own playback.

## Try it with curl

```sh
B=http://localhost:4534/rest
A='u=USER&p=PASSWORD&v=1.16.1&c=curl&f=json'

# Terminal 1: laptop listens for events
curl -N "$B/playbackEvents?$A&deviceId=laptop"

# Terminal 2: laptop starts a queue; note the epoch in the response
curl "$B/savePlayQueueByIndex" -d "$A&deviceId=laptop&deviceName=Laptop&id=TRACK1&id=TRACK2&currentIndex=0"
curl "$B/reportPlayback" -d "$A&deviceId=laptop&epoch=EPOCH&mediaId=TRACK1&mediaType=song&positionMs=5000&state=playing&ignoreScrobble=true"

# Phone takes over; terminal 1 shows "moved"
curl "$B/claimPlayback" -d "$A&deviceId=phone&deviceName=Phone&fromDeviceId=laptop&fromEpoch=EPOCH"

# The laptop's old epoch is now rejected
curl "$B/reportPlayback" -d "$A&deviceId=laptop&epoch=EPOCH&mediaId=TRACK1&mediaType=song&positionMs=9000&state=playing"
```

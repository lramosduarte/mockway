---
id: realtime-chat-ws
name: Realtime room WebSocket mock
mode: ws
tags: [realtime, websocket, streaming]
match:
  method: GET
  path: /v1/ws/rooms/:roomId
---

Mocked WebSocket room endpoint with welcome frame, JSON ping/pong, and `echo:` handling.

## Request

```yaml
validate: warn
error_status: 400
query:
  token:
    type: string
    required: true
```

## Stream

```yaml
heartbeat: 20s
close_code: 1000
close_reason: normal closure
on_connect:
  - delay: 20ms
    type: json
    data:
      event: joined
      room_id: "{{req.params.roomId}}"
      at: "{{now}}"
on_message:
  - when: 'msg.body.type == "ping"'
    type: json
    data:
      type: pong
      room_id: "{{req.params.roomId}}"
      at: "{{now}}"
  - when: 'msg.raw startsWith "echo:"'
    echo: true
```

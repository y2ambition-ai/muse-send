"""VM responder over anonymous pipes, using the pinned SDK's Noise implementation."""
import json
import os
import struct
import sys

sys.path.insert(0, os.environ["MUSE_SDK_SRC"])
from musegadget.noise import envelope as env, framing, transport, noise_xx


def send(b):
    sys.stdout.buffer.write(struct.pack("<I", len(b)) + b)
    sys.stdout.buffer.flush()


def read():
    n, = struct.unpack("<I", sys.stdin.buffer.read(4))
    b = sys.stdin.buffer.read(n)
    assert len(b) == n
    return b


def compact(obj):
    return json.dumps(obj, separators=(",", ":"), ensure_ascii=False).encode()


# Interactive official responder: M3 must authenticate exactly under the M1/M2 transcript.
hs = noise_xx.NoiseXXResponder(payload=b"vm")
hs.initialize()
send(hs.read_message1_and_write_message2(read()))
hs.read_message3(read())
outbound, inbound = hs.split()
decoder = framing.NoiseFrameDecoder()


def request(stream, service):
    while True:
        clear = inbound.decrypt_with_ad(b"", read())
        part = framing.decode_noise_frame(clear)
        assert framing.encode_noise_frame(part) == clear
        assembled = decoder.decode(clear)
        if assembled is not None:
            break
    req = env.decode_service_request(assembled)
    frame = transport.decode_request_envelope(assembled)
    assert req.service == service and frame.stream_id == stream
    assert env.encode_service_request(req) == assembled
    assert env.encode_service_frame(frame) == req.payload
    return frame.value


def respond(frame):
    raw = transport.encode_response_envelope(frame)
    for part in reversed(framing.encode_noise_frames(raw, chunk_id=-123)):
        send(outbound.encrypt_with_ad(b"", part))


def control():
    b = request(1, 6).data
    assert struct.unpack("<I", b[:4]) == (len(b)-4,)
    return json.loads(b[4:])


def packet(obj):
    b = compact(obj)
    return struct.pack("<I", len(b)) + b


head = request(1, 6)
assert (head.verb, head.path, head.end_body) == ("POST", "/api/gadget/control", False)
reg = control()
assert reg["method"] == "link.register" and reg["params"]["commands_v2"] == {}
assert reg["params"]["node_id"] == "test-node" and "commands" not in reg["params"]
assert reg["params"]["is_wakeup_supported"] is False
commands = ["system.run", "file.read", "file.write"]
data = b"".join(packet(dict(method="link.invoke", id=c, command=c)) for c in commands)
data += packet(dict(type="res", id=reg["id"], ok=True))
respond(env.ServiceFrame.response(1, env.ApplicationResponse(status=200, body=data[:2])))
respond(env.ServiceFrame.body_chunk(1, env.BodyChunk(data=data[2:])))
for c in commands:
    refused = control()
    assert refused["id"] == c and refused["method"] == "link.result" and refused["ok"] is False
    assert "payload" not in refused

head = request(2, 0)
assert (head.verb, head.path) == ("POST", "/chat/stream")
assert {h.key for h in head.headers} == {"Content-Type", "x-request-id", "x-app-id"}
body = head.body
part = head
while not part.end_body:
    part = request(2, 0)
    assert len(part.data) <= 16384
    body += part.data
chat = json.loads(body)
assert chat["message"] == "[From: sample]\n" + "&"*int(sys.argv[1])
assert chat["device_id"] == "test-node" and chat["output_modality"] == "text"
mode, session = int(sys.argv[1]), sys.argv[2]
receipt = dict(message_id="test-id")
if session:
    assert chat["session_id"] == session
    receipt.update(session_id="wrong" if mode == 5 else session, is_thread=True)
else:
    assert "session_id" not in chat
    receipt.update(session_id="main")
    if mode == 5:
        receipt.update(is_thread=True)
if mode == 7:  # No receipt.
    sys.exit(0)
if mode == 4:
    receipt.update(is_thread=None)
ack = compact(dict(result=receipt, padding="x"*70000))
respond(env.ServiceFrame.response(2, env.ApplicationResponse(status=409 if mode == 6 else 200, body=ack[:8])))
respond(env.ServiceFrame.body_chunk(2, env.BodyChunk(data=ack[8:], end_body=True)))
assert not sys.stdin.buffer.read(), "unexpected retry"

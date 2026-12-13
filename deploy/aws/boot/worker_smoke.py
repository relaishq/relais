#!/usr/bin/env python3
"""Place one signaling-only call on this worker, check its agent and hang up."""
import json
from pathlib import Path
import re
import secrets
import sys
import time
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import Request, urlopen


def smoke(settings, timeout=180):
    worker = 'http://' + settings['NODE_PRIVATE'] + ':' + settings.get('WORKER_HTTP_PORT', '24701')
    control = 'http://' + settings['CONTROL_PRIVATE'] + ':' + settings.get('CONTROL_HTTP_PORT', '24710')
    agent = settings['WORKER_AGENT']
    # No media or DTLS handshake is sent. Each probe has independent ICE credentials.
    offer = '\r\n'.join((
        'v=0', 'o=- 1 1 IN IP4 127.0.0.1', 's=-', 't=0 0', 'a=group:BUNDLE 0',
        'm=audio 9 UDP/TLS/RTP/SAVPF 111', 'c=IN IP4 0.0.0.0', 'a=mid:0',
        'a=ice-ufrag:' + secrets.token_hex(8), 'a=ice-pwd:' + secrets.token_hex(16),
        'a=fingerprint:sha-256 ' + secrets.token_bytes(32).hex(':'),
        'a=setup:actpass', 'a=rtcp-mux', 'a=rtpmap:111 opus/48000/2', '')).encode()
    create = Request(control + '/calls?' + urlencode({'worker': settings['WORKER_NAME']}),
                     data=offer, headers={'Content-Type': 'application/sdp'})
    deadline = time.monotonic() + timeout
    last_error = None
    while (remaining := deadline - time.monotonic()) > 0:
        try:
            check_call(create, control, worker, agent, min(10, remaining))
            print('worker answered the Opus offer with agent ' + agent)
            return
        except HTTPError as exc:
            # Control, relay pairing and worker registration start concurrently.
            if exc.code not in (409, 503):
                raise
            exc.close()
            last_error = exc
        except OSError as exc:
            # Includes URLError and TimeoutError while connecting or reading.
            last_error = exc
        time.sleep(min(1, max(0, deadline - time.monotonic())))
    raise RuntimeError(f'worker smoke call timed out: {last_error}') from last_error


def check_call(create, control, worker, agent, timeout):
    with urlopen(create, timeout=timeout) as response:
        location = response.headers.get('Location', '')
        if response.status != 201 or not re.fullmatch(r'/calls/[A-Za-z0-9]+', location):
            raise RuntimeError('control did not create the smoke call')
        call_id = location.split('/')[-1]
        check_error = None
        try:
            if (response.headers.get_content_type() != 'application/sdp'
                    or not re.search(rb'^m=audio [1-9][0-9]* UDP/TLS/RTP/SAVPF 111\r?$',
                                     response.read(), re.MULTILINE)):
                raise RuntimeError('worker did not answer the Opus offer')
            with urlopen(worker + '/status?agent-session=' + call_id, timeout=5) as status:
                session = json.load(status)['agent_session']
            if session['id'] != call_id:
                raise RuntimeError('worker reported a different smoke call')
            if agent == 'echo':
                # The legacy Echo snapshot uses ECHO as its application identity.
                matches = not session['name'] and session['state']['Version'] == 0x4543484f
            elif agent == 'demo':
                # This route exists only on a worker running the built-in demo.
                with urlopen(worker + '/demo/agents/' + call_id, timeout=5) as demo:
                    matches = demo.status == 200 and bool(json.load(demo))
            else:
                matches = session['name'] == agent
            if not matches:
                raise RuntimeError('answering worker did not instantiate ' + agent)
        except Exception as exc:
            check_error = exc
            raise
        finally:
            try:
                end_call(control + location)
            except Exception as exc:
                message = f'smoke call cleanup failed: {exc}'
                if check_error is not None:
                    message = f'{check_error}; {message}'
                raise RuntimeError(message) from exc


def end_call(url):
    try:
        with urlopen(Request(url, method='DELETE'), timeout=10):
            pass
    except HTTPError as exc:
        exc.close()
        if exc.code != 404:
            raise


if __name__ == '__main__':
    try:
        smoke(dict(line.split('=', 1) for line in Path(sys.argv[1]).read_text().splitlines()
                   if line and not line.startswith('#')))
    except (KeyError, OSError, RuntimeError, ValueError) as error:
        sys.exit('worker smoke call failed: ' + str(error))

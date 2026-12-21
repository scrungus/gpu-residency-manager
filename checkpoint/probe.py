"""Require a fresh generation with a different answer after every restore."""
import http.client
import os
import json
import sys
import time
import urllib.request

url = "http://127.0.0.1:18129"
for attempt in range(100):
    try:
        with urllib.request.urlopen(url + "/health", timeout=2) as response:
            if response.status == 200:
                break
    except OSError:
        time.sleep(0.25)
else:
    raise SystemExit("replica did not become ready")

i = int(sys.argv[1])
prompt = f"What is {i + 1} + 2? Reply only with the digit."
payload = dict(messages=[dict(role="user", content=prompt)], temperature=0,
               max_tokens=32, cache_prompt=False)
conn = http.client.HTTPConnection("127.0.0.1", 18129, timeout=30)
start = time.monotonic()
conn.request("POST", "/v1/chat/completions", json.dumps(payload), {"Content-Type":"application/json"})
notify = int(sys.argv[2])
if notify >= 0:
    os.write(notify,b"s")
    os.close(notify)
with conn.getresponse() as response:
    if response.status != 200:
        raise SystemExit(f"probe {i}: HTTP {response.status}")
    result = json.load(response)
elapsed_ms = (time.monotonic()-start)*1000
answer = result["choices"][0]["message"]["content"].strip()
if answer != str(i + 3) or not result["usage"]["completion_tokens"]:
    raise SystemExit(f"probe {i} failed")
print(f"probe {i} passed in {elapsed_ms:.1f} ms", file=sys.stderr)

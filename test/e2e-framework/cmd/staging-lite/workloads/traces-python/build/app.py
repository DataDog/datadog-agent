"""Sends a request span with a cache child span every 200ms; DD_TRACE_AGENT_URL, DD_SERVICE and DD_ENV come from the manifest."""

import random
import time

from ddtrace.trace import tracer

RESOURCES = ["GET /orders", "GET /orders/<id>", "POST /orders"]

while True:
    with tracer.trace("flask.request", resource=random.choice(RESOURCES), span_type="web"):
        with tracer.trace("redis.command", resource="GET", span_type="redis"):
            time.sleep(random.uniform(0.005, 0.025))
    time.sleep(0.2)

"""Offline Redis lease and worker-status transcripts for the operator host."""
import io
import unittest
import urllib.error
from http.client import HTTPResponse, IncompleteRead
from unittest.mock import Mock, call, patch

import preview_process as host


class OwnershipTests(unittest.TestCase):
    workers = {"w1": {"http": "http://worker-one", "media": "10.42.10.11:24711"},
               "w2": {"http": "http://worker-two", "media": "10.42.11.12:24711"}}
    parameters = {"workers": workers, "store": "store", "storePort": 1234, "worker": "w1"}

    def observe(self, leases, operation="store-status", layout=host.OWNER_ID_LAYOUT, down=None):
        seed, shard = Mock(), Mock()
        seed.call.return_value = [[0, 16383, ["store", 1234]]]
        shard.scan.side_effect = [list(leases), ["intent"] if operation == "store-status" else []]
        shard.call.side_effect = lambda op, *args: ["1", "0"] if op == "TIME" else leases[args[0]]
        def status(url):
            if down and url in down:
                raise down[url]
            local = dict(inventory_known=True, truncated=False, sessions=0, inventory=[])
            if layout == host.OWNER_ID_LAYOUT:
                local["instance"] = {"http://worker-one/status": "first", "http://worker-two/status": "dial-out:second"}[url]
            return local
        with patch.object(host, "RedisRead", side_effect=[seed, shard]), patch.object(host, "control_password", return_value="test"), patch.object(host, "http", side_effect=status) as read:
            try:
                value = host.execute(operation, dict(self.parameters, redisKeyContract=layout))
                return value, read.call_args_list
            finally:
                seed.close.assert_called_once()
                shard.close.assert_called_once()

    def test_live_leases_match_configured_name_and_reported_instance(self):
        # Raw URL-base64 pairs from Go OwnerID.String: w1/first and w2/dial-out:second.
        value, reads = self.observe({"a": ["dzE.Zmlyc3Q", "1001"], "b": ["dzE.Zmlyc3Q", "2000"],
                                     "c": ["dzI.ZGlhbC1vdXQ6c2Vjb25k", "2000"],
                                     "expired": ["old-address", "1000"], "gone": [None, None]})
        self.assertEqual(value, {"owners": {"w1": 2, "w2": 1}, "transfers": 1})
        self.assertCountEqual(reads, [call("http://worker-one/status"), call("http://worker-two/status")])

    def test_live_lease_with_unknown_identity_refuses_both_reads(self):
        for owner in ("dzE.b2xk", "dzM.Zmlyc3Q", "dzE.", "dzE.Zmlyc3Q=", self.workers["w1"]["media"]):
            for operation in ("store-status", "worker-empty"):
                with self.subTest(owner=owner, operation=operation), self.assertRaisesRegex(ValueError, "unknown authoritative owner"):
                    self.observe({"live": [owner, "2000"]}, operation)

    def test_worker_empty_refuses_exact_owner_despite_empty_local_inventory(self):
        with self.assertRaisesRegex(ValueError, "store still owns calls on worker"):
            self.observe({"live": ["dzE.Zmlyc3Q", "2000"]}, "worker-empty")

    def test_worker_empty_accepts_live_owner_id_on_other_worker(self):
        empty, reads = self.observe({"live": ["dzI.ZGlhbC1vdXQ6c2Vjb25k", "2000"]}, "worker-empty")
        self.assertEqual(empty, {"completed": True})
        self.assertEqual(reads, [call("http://worker-one/status"), call("http://worker-two/status")])

    def test_lease_of_unreachable_worker_counts_for_its_name(self):
        # Right after a crash the leases are still live and /status does not answer.
        leases = {"a": ["dzE.Zmlyc3Q", "2000"], "b": ["dzE.Zmlyc3Q", "2000"], "c": ["dzI.ZGlhbC1vdXQ6c2Vjb25k", "2000"]}
        for failure in (urllib.error.URLError("refused"), ConnectionRefusedError(), TimeoutError(), IncompleteRead(b"{")):
            with self.subTest(failure=type(failure).__name__):
                down = {"http://worker-one/status": failure}
                value, reads = self.observe(leases, down=down)
                self.assertEqual(value, {"owners": {"w1": 2, "w2": 1}, "transfers": 1})
                self.assertEqual(reads.count(call("http://worker-one/status")), 1)
        # w1 answers and is empty. The lease of the lost w2 does not block it.
        down = {"http://worker-two/status": TimeoutError()}
        value, _ = self.observe({"c": leases["c"]}, "worker-empty", down=down)
        self.assertEqual(value, {"completed": True})
        # A name outside the pool stays unknown, and an HTTP error reply is an answer.
        with self.assertRaisesRegex(ValueError, "unknown authoritative owner"):
            self.observe({"live": ["dzM.Zmlyc3Q", "2000"]}, down=down)
        refused = urllib.error.HTTPError("http://worker-one/status", 500, "error", {}, None)
        with self.assertRaises(urllib.error.HTTPError):
            self.observe(leases, down={"http://worker-one/status": refused})

    def test_reply_cut_off_before_its_declared_length_counts_for_its_name(self):
        def cut_off(request, timeout):
            reply = HTTPResponse(Mock(makefile=lambda mode: io.BytesIO(b"HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{")))
            reply.begin()
            return reply
        seed, shard = Mock(), Mock()
        seed.call.return_value = [[0, 16383, ["store", 1234]]]
        shard.scan.side_effect = [["a"], []]
        shard.call.side_effect = [["1", "0"], ["dzE.Zmlyc3Q", "2000"]]
        with patch.object(host, "RedisRead", side_effect=[seed, shard]), patch.object(host, "control_password"), patch.object(host.urllib.request, "build_opener", return_value=Mock(open=cut_off)):
            value = host.execute("store-status", dict(self.parameters, redisKeyContract=host.OWNER_ID_LAYOUT))
        self.assertEqual(value, {"owners": {"w1": 1, "w2": 0}, "transfers": 0})

    def test_pinned_rehearsal_drained_w1_with_w2_lease(self):
        # v0.3.4 and v0.3.5 use Redis key layout 1 and write UDP endpoints.
        leases = {"live": ["10.42.11.12:24711", "2000"]}
        empty, reads = self.observe(leases, "worker-empty", layout=1)
        self.assertEqual(empty, {"completed": True})
        self.assertEqual(reads, [call("http://worker-one/status")])
        store, reads = self.observe(leases, "store-status", layout=1)
        self.assertEqual(store["owners"], {"w1": 0, "w2": 1})
        self.assertEqual(reads, [])

        with self.assertRaisesRegex(ValueError, "store still owns calls on worker"):
            self.observe({"live": ["10.42.10.11:24711", "2000"]}, "worker-empty", layout=1)
        for owner in ("10.42.11.12:24712", "dzI.ZGlhbC1vdXQ6c2Vjb25k"):
            for operation in ("store-status", "worker-empty"):
                with self.subTest(owner=owner, operation=operation), self.assertRaisesRegex(ValueError, "unknown authoritative owner"):
                    self.observe({"live": [owner, "2000"]}, operation, layout=1)

    def test_unproven_layout_or_ambiguous_address_refuses_read(self):
        duplicate = dict(self.workers, w2=self.workers["w1"])
        layout, owner = ("unknown store key layout", "store-layout-unknown"), ("unknown authoritative owner", "store-unknown-owner")
        for args, (message, code) in (({}, layout), ({"redisKeyContract": 12}, layout), ({"redisKeyContract": host.OWNER_ID_LAYOUT + 1}, layout),
                                      ({"redisKeyContract": 1, "workers": duplicate}, owner)):
            with self.subTest(args=args), patch.object(host, "control_password"), patch.object(host, "RedisRead"), self.assertRaisesRegex(ValueError, message) as raised:
                host.execute("store-status", dict(self.parameters, **args))
            self.assertEqual(host.read_failure(raised.exception), code)

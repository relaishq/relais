"""Offline Redis lease and worker-status transcripts for the operator host."""
import unittest
from unittest.mock import Mock, call, patch

import preview_process as host


class OwnershipTests(unittest.TestCase):
    workers = {"w1": {"http": "http://worker-one", "media": "10.0.0.1:9000"},
               "w2": {"http": "http://worker-two", "media": "10.0.0.2:9000"}}
    parameters = {"workers": workers, "store": "store", "storePort": 1234, "worker": "w1"}

    def observe(self, leases, operation="store-status"):
        seed, shard = Mock(), Mock()
        seed.call.return_value = [[0, 16383, ["store", 1234]]]
        shard.scan.side_effect = [list(leases), ["intent"] if operation == "store-status" else []]
        shard.call.side_effect = lambda op, *args: ["1", "0"] if op == "TIME" else leases[args[0]]
        def status(url):
            instance = {"http://worker-one/status": "first", "http://worker-two/status": "dial-out:second"}[url]
            return dict(instance=instance, inventory_known=True, truncated=False, sessions=0, inventory=[])
        with patch.object(host, "RedisRead", side_effect=[seed, shard]), patch.object(host, "control_password", return_value="test"), patch.object(host, "http", side_effect=status) as read:
            try:
                return host.execute(operation, self.parameters), read.call_args_list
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
        for owner in ("dzE.b2xk", "dzM.Zmlyc3Q", "dzE.", "dzE.Zmlyc3Q=", "10.0.0.1:9000"):
            for operation in ("store-status", "worker-empty"):
                with self.subTest(owner=owner, operation=operation), self.assertRaisesRegex(ValueError, "unknown authoritative owner"):
                    self.observe({"live": [owner, "2000"]}, operation)

    def test_worker_empty_refuses_exact_owner_despite_empty_local_inventory(self):
        with self.assertRaisesRegex(ValueError, "store still owns calls on worker"):
            self.observe({"live": ["dzE.Zmlyc3Q", "2000"]}, "worker-empty")

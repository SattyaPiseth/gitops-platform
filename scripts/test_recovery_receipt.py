import unittest

from check_recovery_receipt import screen


class ReceiptTest(unittest.TestCase):
    def test_independent_gates(self):
        for service in ("etcd", "vault-raft"):
            receipt = dict(service=service, generation="lab", source=950, verified=980,
                           retain_until=1100, drill_completed=900, restore_seconds=25,
                           independent=True, encrypted=True, integrity_verified=True,
                           isolated_restore_passed=True)

            def passes(data):
                return screen(service, data, 1000, 60, 30, 200)

            self.assertTrue(passes(receipt))
            for field in receipt:
                partial = receipt.copy()
                del partial[field]
                self.assertFalse(passes(partial))
            for key, value in dict(source=900, verified=940, retain_until=1000,
                                   restore_seconds=31, drill_completed=799,
                                   integrity_verified="true", independent=False,
                                   service="other", encrypted=False).items():
                self.assertFalse(passes({**receipt, key: value}))

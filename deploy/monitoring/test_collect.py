import unittest
import collect


class CapacityTests(unittest.TestCase):
    def test_percentile_is_bucket_bound_not_average(self):
        self.assertIsNone(collect.percentile([0]*8))
        self.assertEqual(collect.percentile([0, 0, 96, 0, 0, 0, 0, 4]), 100)
        self.assertEqual(collect.percentile([0, 0, 90, 0, 0, 0, 0, 10]), '>3000')

    def test_restart_baseline_and_counter_deltas(self):
        old = {'http': {'uptime_seconds': 100, 'groups': {'chat': {'requests': 20, 'server_errors': 0, 'duration_bucket_counts': [0, 0, 20, 0, 0, 0, 0, 0]}}},
               'pool': {'acquires': 20, 'wait_ms_total': 4000, 'empty_acquires': 2, 'cancelled': 0}}
        new = {'http': {'uptime_seconds': 160, 'groups': {'chat': {'requests': 80, 'server_errors': 1, 'duration_bucket_counts': [0, 0, 80, 0, 0, 0, 0, 0]}}},
               'pool': {'acquires': 80, 'wait_ms_total': 4060, 'empty_acquires': 3, 'cancelled': 1}}
        delta = collect.runtime_delta(new, old, 60)
        self.assertEqual(delta['groups']['chat']['rps'], 1)
        self.assertEqual(delta['groups']['chat']['p95_upper_ms'], 100)
        self.assertEqual(delta['pool_wait_ms_per_acquire'], 1)
        self.assertEqual(delta['pool_cancelled'], 1)
        self.assertTrue(collect.runtime_delta(new, None, 60)['baseline'])
        new['http']['uptime_seconds'] = 1
        self.assertTrue(collect.runtime_delta(new, old, 60)['baseline'])

    def test_alerts_require_sustained_conditions_and_missing_is_not_healthy(self):
        report = {'host': {'cpu_percent': 90, 'memory_used_percent': 20, 'disk_used_percent': 10},
                  'database': {'connections': 10, 'max_connections': 100},
                  'checks': {'api_ready': True}, 'containers': []}
        alerts, streaks = collect.assess(report, {})
        self.assertEqual(alerts, [])
        alerts, streaks = collect.assess(report, streaks)
        self.assertEqual(alerts, [])
        alerts, streaks = collect.assess(report, streaks)
        self.assertIn('host_cpu', alerts)
        report['host']['cpu_percent'] = 5
        self.assertNotIn('host_cpu', collect.assess(report, streaks)[0])
        del report['database']
        for _ in range(3):
            alerts, streaks = collect.assess(report, streaks)
        self.assertIn('database_unavailable', alerts)

    def test_database_copy_alerts_only_when_sustained(self):
        base = {'host': {'cpu_percent': 5, 'memory_used_percent': 20, 'disk_used_percent': 10},
                'checks': {'api_ready': True}, 'containers': []}
        healthy = dict(base, database={'connections': 10, 'max_connections': 100, 'copy_slot_present': True,
                                       'copy_connected': True, 'copy_behind_bytes': 1024, 'copy_lag_seconds': 0.01})
        streaks = {}
        for _ in range(3):
            alerts, streaks = collect.assess(healthy, streaks)
        self.assertEqual(alerts, [])
        # The main host sees no copy fields (None) and never raises copy alerts.
        main = dict(base, database={'connections': 10, 'max_connections': 100, 'copy_slot_present': None,
                                    'copy_connected': None, 'copy_behind_bytes': None, 'copy_lag_seconds': None})
        streaks = {}
        for _ in range(3):
            alerts, streaks = collect.assess(main, streaks)
        self.assertEqual(alerts, [])
        down = dict(base, database=dict(healthy['database'], copy_connected=False, copy_behind_bytes=0))
        streaks = {}
        alerts, streaks = collect.assess(down, streaks)
        alerts, streaks = collect.assess(down, streaks)
        self.assertNotIn('database_copy_disconnected', alerts)
        alerts, streaks = collect.assess(down, streaks)
        self.assertIn('database_copy_disconnected', alerts)
        behind = dict(base, database=dict(healthy['database'], copy_lag_seconds=400))
        streaks = {}
        for _ in range(3):
            alerts, streaks = collect.assess(behind, streaks)
        self.assertEqual(alerts, ['database_copy_behind'])
        self.assertIn("slot_name='app2_standby'", collect.DB_HEALTH)


if __name__ == '__main__':
    unittest.main()

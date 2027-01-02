import http.client
import http.server
import json
import os
import threading
import time
import unittest
from pathlib import Path
from uuid import UUID


@unittest.skipUnless(os.getenv('G14_TARGETS'), 'requires disposable G14 fixture')
class AutomaticSync(unittest.TestCase):
    def request(self, path, method='GET'):
        conn = http.client.HTTPConnection('127.0.0.1', 18770, timeout=120)
        try:
            headers = {'Authorization': 'Bearer ' + os.environ['G14_ADMIN_TOKEN'],
                       'Content-Type': 'application/json'}
            conn.request(method, '/api/v1/' + path, '{}' if method == 'POST' else None, headers)
            response = conn.getresponse()
            self.assertEqual(response.status, 202 if method == 'POST' else 200)
            return json.load(response)
        finally:
            conn.close()

    def setUp(self):
        targets = json.loads(Path(os.environ['G14_TARGETS']).read_bytes())
        self.assertEqual(targets['url'], 'http://127.0.0.1:18770')
        self.assertEqual(targets['fixture_origin'], 'https://127.0.0.1:19443')
        self.kb = str(UUID(targets['git']['kb']))
        self.docs = targets['git']['docs']
        manifest = Path(__file__).parent / 'fixtures' / 'manifest.json'
        entries = json.loads(manifest.read_bytes())
        expected = {entry['doc_key']: f"{targets['fixture_origin']}/test/corpus/src/commit/"
                                      f"{entry['commit']}/{entry['path']}" for entry in entries}
        self.assertEqual(len(self.docs), 16)
        self.assertEqual({doc['key']: doc['source_url'] for doc in self.docs.values()}, expected)
        source_id, = {doc['source_id'] for doc in self.docs.values()}
        self.path = 'datasource/' + str(UUID(source_id))
        source = self.request(self.path)
        self.assertEqual(source['knowledge_base_id'], self.kb)
        self.assertEqual(source['type'], 'git_repo')
        config = source['config']
        self.assertEqual(config['settings']['repo_url'], targets['fixture_origin'] + '/test/corpus.git')
        self.assertEqual(config['settings']['branch'], 'sample')
        self.assertEqual(config['git_sync']['mode'], 'automatic')
        self.assertEqual(config['git_sync']['include'], ['**/*.md'])
        self.assertFalse(config['git_sync']['exclude'])

    def inventory(self):
        rows = self.request(f'knowledge-bases/{self.kb}/knowledge?page=1&page_size=100')['data']
        self.assertCountEqual([row['id'] for row in rows], self.docs.keys())
        for row in rows:
            expected = self.docs[row['id']]
            metadata = row['metadata']
            self.assertEqual(metadata['datasource_id'], expected['source_id'])
            self.assertEqual(metadata['external_id'], expected['external_id'])
            self.assertEqual(metadata['source_url'], expected['source_url'])
            self.assertEqual(row['parse_status'], 'completed')
            self.assertEqual(row['enable_status'], 'enabled')
        return {row['id']: (row['updated_at'], row['file_hash'], row['metadata']) for row in rows}

    def test_reconcile_skips_ready_documents(self):
        before = self.inventory()
        queued = self.request(self.path + '/git/reconcile', 'POST')
        preview = str(UUID(queued['preview_id']))
        for _ in range(60):
            task = self.request(f'{self.path}/git/previews/{preview}/task')
            if task['status'] not in ('queued', 'running', 'processing'):
                break
            time.sleep(1)
        self.assertEqual(task['id'], queued['id'])
        self.assertEqual(task['status'], 'completed')
        self.assertEqual(task['total'], 16)
        self.assertCountEqual([item['path'] for item in task['results']],
                              [row[2]['path'] for row in before.values()])
        for result in task['results']:
            self.assertEqual(result['kind'], 'unchanged')
            self.assertEqual(result['status'], 'skipped')
        self.assertEqual(self.inventory(), before)

    def test_retrieval_key_cannot_start_sync(self):
        conn = http.client.HTTPConnection('127.0.0.1', 18770, timeout=30)
        try:
            headers = {'X-API-Key': os.environ['G07_API_KEY'], 'Content-Type': 'application/json'}
            conn.request('POST', '/api/v1/' + self.path + '/git/sync', '{}', headers)
            self.assertEqual(conn.getresponse().status, 403)
        finally:
            conn.close()

    def test_unchanged_poll_preserves_history_and_publications(self):
        before = self.inventory()
        history = self.request(self.path + '/git/tasks')
        self.assertGreater(history['total'], 0)
        self.assertEqual(history['tasks'][0]['status'], 'completed')
        poll = self.request(self.path + '/git/sync', 'POST')
        self.assertEqual(poll['status'], 'unchanged')
        self.assertFalse(poll['id'])
        self.assertEqual(self.request(self.path + '/git/tasks'), history)
        self.assertEqual(self.inventory(), before)


@unittest.skipUnless(os.getenv('G14_RSS_KB'), 'requires a dedicated empty RSS knowledge base')
class RSSDefaults(unittest.TestCase):
    def test_rss_defaults(self):
        kb = str(UUID(os.environ['G14_RSS_KB']))
        headers = {'Authorization': 'Bearer ' + os.environ['G14_ADMIN_TOKEN'], 'Content-Type': 'application/json'}

        def request(path, body=None):
            conn = http.client.HTTPConnection('127.0.0.1', 18770, timeout=30)
            try:
                conn.request('POST' if body else 'GET', '/api/v1/' + path,
                             json.dumps(body) if body else None, headers)
                response = conn.getresponse()
                self.assertIn(response.status, (200, 201))
                return json.load(response)
            finally:
                conn.close()

        self.assertEqual(request('knowledge-bases/' + kb)['data']['name'], 'G14 rss')
        fetched = threading.Event()

        class Feed(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(200)
                self.send_header('Content-Type', 'application/rss+xml')
                self.end_headers()
                self.wfile.write(b'<rss version="2.0"><channel><title>Fixture</title><description>Test</description>'
                                 b'<link>https://example.invalid/</link></channel></rss>')
                fetched.set()

        with http.server.HTTPServer(('127.0.0.1', 0), Feed) as server:
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            try:
                config = dict(type='rss', settings=dict(feed_urls=f'http://127.0.0.1:{server.server_port}/feed'))
                created = request('datasource', dict(type='rss', name='G14 RSS', knowledge_base_id=kb, config=config))
                self.assertTrue(fetched.is_set())
                saved = request('datasource/' + str(UUID(created['id'])))
            finally:
                server.shutdown()
                thread.join()
        for source in (created, saved):
            self.assertEqual(source['knowledge_base_id'], kb)
            self.assertEqual(source['type'], 'rss')
            self.assertNotIn('git_sync', source['config'])
            self.assertEqual(source['sync_mode'], 'incremental')
            self.assertEqual(source['status'], 'active')
            self.assertEqual(source['conflict_strategy'], 'overwrite')
            self.assertEqual(source['sync_log_retention_days'], 30)
            self.assertIs(source['sync_deletions'], False)
            self.assertEqual(source['sync_schedule'], '')

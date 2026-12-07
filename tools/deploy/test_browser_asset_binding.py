import hashlib
import tempfile
import unittest
from pathlib import Path
from browser_asset_binding import Refuse, asset_paths, source_binding, verify_live

class BrowserBindingTests(unittest.TestCase):
    def test_qualified_new_assets_not_previous_literals(self):
        html=b'<script src="/assets/new.js"></script><link rel="stylesheet" href="/assets/new.css">'
        data={"/assets/new.js":b"new js", "/assets/new.css":b"new css"}
        binding={"source":"a"*40,"assets":{p:hashlib.sha256(b).hexdigest() for p,b in data.items()}}
        self.assertEqual(verify_live(binding,"a"*40,html,data.__getitem__),sorted(data))
        with self.assertRaises(Refuse):verify_live(binding,"b"*40,html,data.__getitem__)
        with self.assertRaises(Refuse):verify_live(binding,"a"*40,html.replace(b"new.js",b"old.js"),data.__getitem__)
        with self.assertRaises(Refuse):verify_live(binding,"a"*40,html,lambda p:b"wrong")
    def test_unsafe_missing_duplicate_refused(self):
        for html in [b'',b'<script src="https://other/a.js"></script>',b'<script src="/assets/../a.js"></script>',b'<script src="/assets/a.js"></script><script src="/assets/a.js"></script>']:
            with self.assertRaises(Refuse):asset_paths(html)

    def test_binding_reads_the_built_stage_and_refuses_missing_assets(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            (root/"assets").mkdir()
            (root/"index.html").write_bytes(b'<script src="/assets/a.js"></script><link rel="stylesheet" href="/assets/a.css">')
            (root/"assets"/"a.js").write_bytes(b"js")
            with self.assertRaises(Refuse):source_binding(root,"a"*40)  # a.css missing
            (root/"assets"/"a.css").write_bytes(b"css")
            self.assertEqual(source_binding(root,"a"*40)["source"],"a"*40)
            self.assertEqual(source_binding(root,"a"*40)["assets"],{"/assets/a.css":hashlib.sha256(b"css").hexdigest(),"/assets/a.js":hashlib.sha256(b"js").hexdigest()})
            with self.assertRaises(Refuse):source_binding(root,"HEAD")

if __name__=="__main__":unittest.main()

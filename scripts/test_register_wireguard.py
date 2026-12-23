import base64
from copy import deepcopy
import unittest
from register_wireguard import register


class RegistrationTests(unittest.TestCase):
    def test_register(self):
        old = base64.b64encode(bytes(32)).decode()
        new = base64.b64encode(bytes(range(32))).decode()
        env = [{"name": "MESH_DIRECTORY_AUTHORITIES", "value": old}]
        directory = {"uri": "https://private", "etag": "one",
                     "template": {"containers": [{"image": "unchanged", "env": env}]}}
        gateway = deepcopy(directory)
        gateway["uri"] = "https://gateway"
        gateway["template"]["containers"][0]["env"].append(
            {"name": "MESH_DIRECTORY_UPSTREAM", "value": "https://private"})
        changes = []

        def call(resource, patch=None):
            obj = gateway if resource.endswith("-grants") else directory
            if not patch:
                return deepcopy(obj)
            self.assertEqual(patch["etag"], "one")
            obj.update(patch)
            changes.append(resource)
            return {"done": True}

        with self.assertRaises(ValueError):
            register(call, "project", "region", "https://other", new)
        self.assertFalse(changes)
        for _ in range(2):
            register(call, "project", "region", gateway["uri"], new)
        self.assertEqual(len(changes), 2)
        for obj in (directory, gateway):
            container, = obj["template"]["containers"]
            self.assertEqual(container["image"], "unchanged")
            self.assertEqual(set(container["env"][0]["value"].split(",")), {old, new})

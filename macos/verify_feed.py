"""Check that the signed enclosure matches the app and its release URL."""
import plistlib
from pathlib import Path
import subprocess
import sys
from xml.etree import ElementTree as ET
from zipfile import ZipFile

feed, archive, prefix = sys.argv[1:]
with ZipFile(archive) as bundle:
    info = plistlib.loads(bundle.read("Mesh.app/Contents/Info.plist"))
ns = "{http://www.andymatuschak.org/xml-namespaces/sparkle}"
channel = ET.parse(feed).find("channel")
item = channel.find("item")
enclosure = item.find("enclosure")
if (channel.findtext(ns + "bundleIdentifier") != info["CFBundleIdentifier"]
        or item.findtext(ns + "version") != info["CFBundleVersion"]
        or enclosure.get("url") != prefix + "Mesh.app.zip"
        or int(enclosure.attrib["length"]) != Path(archive).stat().st_size):
    sys.exit("Feed does not match the Mesh release")
subprocess.run(["xcrun", "swift", Path(__file__).with_name("verify-update.swift"),
                archive, info["SUPublicEDKey"], enclosure.attrib[ns + "edSignature"]], check=True)

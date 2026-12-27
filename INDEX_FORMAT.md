# Format of the index folder

This describes the files that `s3gallery-index` writes and the app reads, in enough detail to write another
reader. It describes **version 2**. The code is in [`index/index.go`](index/index.go) (format, Go reader and writer),
[`main.go`](main.go) (indexer) and
[`S3Index.kt`](https://github.com/fbattke-de/s3gallery/blob/main/app/src/main/kotlin/org/fossify/gallery/s3/S3Index.kt) (reader of the app).

1. [Overview](#1-overview)
2. [manifest.json](#2-manifestjson)
3. [index-&lt;hash&gt;.bin.gz](#3-index-hashbingz)
4. [Thumbnail packs](#4-thumbnail-packs)
5. [Preview packs](#5-preview-packs)
6. [Reading](#6-reading)
7. [Writing and updating](#7-writing-and-updating)
8. [Versions](#8-versions)
9. [Limits](#9-limits)
10. [A small reader in Python](#10-a-small-reader-in-python)

## 1. Overview

The index is a folder named `.s3gallery` at the top of the photo library. The indexer can also write it to another place
(`--index`), but the app only looks there:

    .s3gallery/
    ├── manifest.json                     names the current index file
    ├── index-dec9907ca53e5dea.bin.gz     metadata of all photos and videos
    ├── packs/
    │   ├── 2024-03-b99f6229ca7b9023.pack thumbnails of one month
    │   └── 2024-05-4dc85f6ba2b5434d.pack
    └── previews/
        └── 6382e7881e6a6110.pack         screen-sized pictures

| File | Name | Changes |
|---|---|---|
| `manifest.json` | fixed | replaced with every new index |
| `index-<hash>.bin.gz` | hash of the compressed file | never |
| `packs/<month>-<hash>.pack` | month as `YYYY-MM` and hash of the file | never |
| `previews/<hash>.pack` | hash of the file | never |

`<hash>` is the first 8 bytes of the SHA-256 of the file's content, as 16 lowercase hexadecimal digits. A file with a
hash in its name can be cached for as long as the current index refers to it. A changed index gets a new file with a
new name, and `manifest.json` is the only file that is ever overwritten, apart from the repair of
[damaged files](#damaged-packs).

The folder can also hold files that the current index does not refer to: older ones that will be deleted later
([section 7](#7-writing-and-updating)), and packs of a run that has not finished yet. A reader starts at
`manifest.json` and never needs to list the folder.

**Encryption is not part of this format.** When the library is on an rclone `crypt` remote, rclone encrypts names and
contents of these files just like the photos. All names, sizes and offsets in this document refer to the decrypted
files. Without `crypt`, everything is readable, including file names, coordinates and place names.

## 2. manifest.json

A JSON object, UTF-8:

```json
{
  "version": 2,
  "library": "/path/to/library",
  "index": "index-dec9907ca53e5dea.bin.gz",
  "index_size": 632,
  "items": 9,
  "packs": 3,
  "pack_bytes": 39585,
  "created": "2026-12-27T00:24:36Z",
  "settings": "400/1600q80/1000000"
}
```

| Field | Type | Meaning |
|---|---|---|
| `version` | integer | version of the format, the same number as in the index file |
| `library` | string | the library as the indexer saw it: an absolute local path or an rclone remote. Only informative; it usually means nothing to a reader on another device |
| `index` | string | name of the current index file, relative to the index folder |
| `index_size` | integer | size of that file in bytes, compressed |
| `items` | integer | number of photos and videos in the index |
| `packs` | integer | number of thumbnail packs, without preview packs |
| `pack_bytes` | integer | total size of the thumbnail packs in bytes, without preview packs |
| `created` | string | when this manifest was written, RFC 3339, UTC, whole seconds. A run that changes nothing does not write a new manifest, so this is not the time of the last run |
| `settings` | string | how the pictures were made, see below. Only the indexer needs it. Missing in early manifests of version 2 |

`settings` is `<thumbnail size>/<preview size>q<preview JPEG quality>/<limit>`. The sizes are the longer side in
pixels, and originals above the limit in bytes get a preview. Readers should treat it as an opaque string and ignore
fields they do not know.

## 3. index-&lt;hash&gt;.bin.gz

One gzip stream. The decompressed data is a sequence of values without padding or alignment. There are no offsets to
the sections, so the file has to be read from start to end.

### Data types

| Type | Encoding |
|---|---|
| `u8`, `u16`, `u32` | unsigned integer, **big-endian** |
| `i32`, `i64` | signed integer, two's complement, big-endian |
| `f32` | IEEE 754 single precision, big-endian |
| `string` | `u16` length in bytes, then that many bytes of UTF-8, no terminator |
| `list of T` | `u32` number of entries, then the entries |

### Sections

| # | Section | Type | Meaning |
|---|---|---|---|
| 1 | magic | `u32` | `0x53334958`, the ASCII characters `S3IX` |
| 2 | version | `u32` | `2` |
| 3 | library | `string` | same as `library` in the manifest |
| 4 | dirs | list of `string` | folders that directly contain at least one item |
| 5 | places | list of `string` | place names |
| 6 | packs | list of pack | thumbnail packs, oldest photos first |
| 7 | preview packs | list of pack | packs with screen-sized pictures |
| 8 | items | list of item | photos and videos, newest first |

The data ends after the last item. Lists 4 to 8 can be referred to by position, counting from 0.

**dirs**: paths relative to the library, separated by `/`, without a slash at the start or end. The empty string is
the library itself. A folder that has only subfolders is not in the list. The order has no meaning.

**places**: `Town, Region, CC`, where `CC` is the two-letter country code, for example
`Luzern, Lucerne, CH`. The region is left out when it is unknown or has the same name as the town. It is
the nearest town within 40 km from an offline list (GeoNames). The order has no meaning.

### Pack

| # | Field | Type | Meaning |
|---|---|---|---|
| 1 | name | `string` | path relative to the index folder, for example `packs/2024-05-4dc85f6ba2b5434d.pack` |
| 2 | size | `u32` | size of the file in bytes. For a preview pack, `0` means unknown; this can happen in an index that was published while the indexer was still running |
| 3 | count | `u32` | number of items in this index that have a picture in this pack |

### Item

An item takes 82 bytes plus the length of its name.

| # | Field | Type | Meaning |
|---|---|---|---|
| 1 | dir | `u32` | position in *dirs* |
| 2 | name | `string` | file name with extension |
| 3 | size | `i64` | size of the original in bytes, always more than 0 |
| 4 | modified | `i64` | modification time of the original, milliseconds since 1970-01-01 UTC |
| 5 | taken | `i64` | when it was taken, milliseconds since 1970-01-01 UTC, always filled, see below |
| 6 | width | `u32` | in pixels, as displayed; `0` = unknown |
| 7 | height | `u32` | in pixels, as displayed; `0` = unknown |
| 8 | type | `u8` | see below |
| 9 | duration | `u32` | of a video in seconds, rounded; `0` for everything else, for very short videos or when unknown |
| 10 | place | `i32` | position in *places*, `-1` = none |
| 11 | latitude | `f32` | degrees, north is positive |
| 12 | longitude | `f32` | degrees, east is positive. Latitude and longitude both `0` = no position |
| 13 | pack | `i32` | position in *packs*, `-1` = no thumbnail |
| 14 | offset | `u32` | where the thumbnail starts in the pack, in bytes. Without a thumbnail, it has no meaning and is not always 0 |
| 15 | length | `u32` | size of the thumbnail in bytes, `0` = no thumbnail |
| 16 | preview pack | `i32` | position in *preview packs*, `-1` = no preview, use the original |
| 17 | preview offset | `u32` | where the preview starts in the pack, in bytes; `0` without a preview |
| 18 | preview length | `u32` | size of the preview in bytes; `0` without a preview |
| 19 | color | 3 × `u8` | red, green, blue: average color of the thumbnail, for a placeholder until it is loaded. Black without a thumbnail |

**Order.** Items are sorted by *taken*, newest first. Items with the same time are sorted by their path, ascending,
byte by byte (`B` comes before `a`).

**Type** depends only on the extension, upper or lower case:

| Code | Type | Extensions |
|---|---|---|
| 0 | image | jpg jpeg png webp bmp heic heif avif tif tiff |
| 1 | video | mp4 mkv webm avi 3gp mov m4v 3gpp mts m2ts mpg mpeg wmv flv |
| 2 | GIF | gif |
| 3 | RAW | dng orf nef arw rw2 cr2 cr3 raf |

**Modified** is the time of the local file, if the indexer had one. For a library that exists only on the remote, it
is the time reported by the storage, which with S3 is the time of the upload.

**Taken** is the first of these that is known:

1. The date in the file. For pictures, the EXIF tags `DateTimeOriginal`, `DateTimeDigitized` and `DateTime` in this
   order; for videos, `creation_time` or `com.apple.quicktime.creationdate` of the container, the last valid one if
   both exist. Dates before 1971 or more than 48 hours in the future are ignored.
2. A date in the file name, such as `IMG_20240501_143000.jpg` or `IMG-20240315-WA0003.jpg`. Without a time of day, it
   is 12:00:00. The same limits apply.
3. *modified*: the time of the local file, else the one of the storage.

The index does not say which one was used. EXIF dates and names have no time zone: they are read as local time of the
computer **that ran the indexer**, and a time zone in EXIF is ignored. To show the time that the camera showed, a
reader has to use the time zone of that computer. Dates of videos have their own time zone.

**Rotation.** There is no field for it. Thumbnails and previews are already upright and have no EXIF data. *Width* and
*height* are also those of the upright picture. An original keeps its EXIF orientation, so whoever shows it has to
apply it. For RAW files, *width* and *height* are those of the JPEG embedded in the file, if there is one.

**RAW files without an embedded JPEG** can be DNG files that a program wrote, such as panoramas. If nothing else can read
them and they hold a finished picture with three colors per pixel, the indexer converts it to sRGB with the black and
white level, white balance, color matrix and exposure in the file. *Width* and *height* are then those of that picture,
and without an EXIF date, *taken* is the one in the XMP metadata. The pattern of a camera sensor is not converted.

**Unreadable files** are listed, too, with *pack* `-1` and *length* `0`, for example damaged photos or formats for which
a tool is missing. Their size in pixels and color are usually `0`.

**What is not listed:** empty files, other file types, everything in hidden files and folders (a name that starts with
`.`), the folders `Originals` and `.picasaoriginals`, and whatever the user excluded. Files that only have the name of a
photo or video are not listed either, such as a text called `notes.jpg`. The index is therefore not a complete list of
the library.

To find those, the indexer looks at the first 64 KB of files that it could not read. If they do not start like any known
image or video format, the file is left out. A file that starts with zeros only is probably a damaged photo and stays.
PDF and PostScript files are never made into a picture.

## 4. Thumbnail packs

A pack is nothing but JPEG files one after the other, without header, separators or table of contents. A thumbnail is
found only through its item:

    thumbnail = bytes [offset, offset + length) of packs[item.pack]

- JPEG, quality 70, longer side at most 400 pixels by default (first number in `settings`). Smaller pictures are not
  enlarged. Transparent areas are white. The color profile of a JPEG original is kept if it has at most
  1024 bytes and is not sRGB. A thumbnail without a profile is to be shown as sRGB.
- A video gets the frame at one second, or the first one if it is very short or that fails.
- The first thumbnail starts at 0 and there are no gaps. Within a pack, they are ordered from old to new, the opposite
  of the items.
- A pack holds pictures of only one month: the month of *taken* **in UTC**, so a photo taken around midnight on the
  first of a month can be in the neighboring pack. The month in the name is only for humans.
- A month is split after every 250 items, counted from the oldest. Items without a thumbnail count, too, so *count*
  can be smaller. A pack is never empty.

Oldest first means that new photos only change the last pack of the current month. A photo added in the middle of a
month changes the packs of this month from there on.

## 5. Preview packs

The layout is the same: JPEG files one after the other.

    preview = bytes [preview offset, preview offset + preview length) of previewPacks[item.previewPack]

- JPEG, quality 80, longer side at most 1600 pixels by default (second number in `settings`), not enlarged,
  transparent areas white. The color profile of a JPEG original is kept if it has at most 65,000 bytes and is not
  sRGB.
- Converted RAW files without an embedded JPEG can be larger if they are very wide or high: the shorter side gets up to
  half the preview size (800 pixels), as long as the longer one has at most 2.5 times the preview size (4000 pixels).
- An item has a preview if it is an image or RAW file that could be read, and
  - its format is one that Android does not open everywhere: anything except jpg, jpeg, png, webp and bmp; or
  - it is larger than the limit (third number in `settings`, 1,000,000 bytes by default) **and** the preview has less
    than half the size of the original or the original's longer side is more than twice the size of a preview.
- Videos and GIFs never have one.
- The pictures are in the order in which they were processed, and one pack holds photos from any time.
- A pack is closed as soon as it has at least 32 MiB, so it is larger than that by up to one picture. At the end of a
  run, and before an intermediate index is published, the rest goes into a smaller pack.
- At the end of a run, packs of which less than 8 MiB is still in use are merged into new ones. This happens if there
  are at least two of them, or if less than half of one is still in use.
- Because of deleted and changed photos, a pack can contain pictures that no item refers to.
- Several items can refer to the same picture, for example when the library has two copies of a photo.

Version 1 had one file per picture instead, see [section 8](#8-versions).

## 6. Reading

1. Read `manifest.json`. If the name in `index` is already known, everything is up to date.
2. Load the file named in `index` and compare its size with `index_size`. Decompress it, check magic and version, then
   read all sections. Only now replace the previous index with it.
3. For a thumbnail, load the pack with this item's thumbnail and cut it out. It is best to load and keep whole packs:
   with 250 small pictures each, that takes far fewer requests. Compare the size of the file with *size*. Packs that
   the new index no longer lists can be deleted from the local cache.
4. To show a picture in full, request only the bytes of the preview from its pack (HTTP `Range`, or
   `rclone cat --offset <preview offset> --count <preview length>`). Without a preview, load the original.
5. For zooming, sharing and videos, load the original. Its path is relative to the **library**, not to the index
   folder:

       path = name              if dirs[dir] is empty
       path = dirs[dir]/name    otherwise

   Its size should be *size*. If it is not, the photo was changed after the index was made.

With rclone `crypt`, the offsets cannot be used directly on the encrypted file; rclone converts them when it is asked
for a part of the decrypted file.

**What can go wrong**

- *No `manifest.json`*: there is no index yet. With `crypt`, a wrong password looks the same, because the names are
  encrypted.
- *The index file is missing or has the wrong size*: probably an unfinished upload. Keep using the previous index and
  try again later.
- *A pack is missing or has the wrong size*: the index can be on the remote before all packs are. Show the item with
  its *color*, and try again later. For a missing preview, the original can be used.
- *An original is missing*: it was deleted or moved after the index was made, or was not uploaded.
- *Unknown version*: do not try to read the file, neither a newer nor an older one. Keep the previous index and tell
  the user to update.
- Positions in lists should be checked before use, and `-1` handled.

**What the app does:** it looks for a new manifest when it is opened or refreshed, but at most every five minutes
unless the user asks for it. It checks the version in the index file, not the one in the manifest. It downloads
thumbnail packs as a whole and keeps them, the newest first unless one is needed for the screen, and previews one by
one. It always uses the folder `.s3gallery` in the library that the user has chosen, and ignores `library`.

## 7. Writing and updating

### Order

The indexer writes the files in this order:

1. Preview packs, already while the photos are being processed.
2. Thumbnail packs that do not exist yet or are damaged.
3. The new index file.
4. `manifest.json`.

So everything that an index refers to exists before the manifest names it. When the content is the same as before, the
index file gets the same name, and nothing is written.

During long runs, an intermediate index is published every 20 minutes (`--publish-every`). It has the same format, but
contains only the photos that are finished, including those from earlier runs. As the newest are processed first, the
older ones are missing. In exchange for being early, one detail can be incomplete: the *size* of a preview pack can be
`0`. If the run is stopped, the last published index stays valid.

If the index folder is local, every file is first written completely under a temporary name ending in `.tmp`, saved to
the disk and then renamed. So a file with a name from [section 1](#1-overview) is always complete, even if the indexer
is killed or the power fails. The temporary files are in the indexer's cache, outside of the library. Only if the cache
is on another file system, they are in the index folder next to the final file. After a hard stop, one can be left
there; readers ignore it, and the next run deletes it.

### Old files

After a complete run, files that the new index does not refer to are noted with the current time. They are deleted at
the end of the first complete run **more than 14 days** later, if they are still not referred to. Until then, devices
with an older index can go on loading packs. The dates are in the indexer's cache, so without the cache the 14 days
start again. Only files with names as described in [section 1](#1-overview) are ever deleted, and the indexer refuses
to use a folder that contains anything else at its top level.

### Uploading

When the library is local and gets uploaded afterwards, the order is up to the program that uploads it. With a plain
`rclone sync`, the manifest can arrive before the files it refers to. A reader as described in
[section 6](#6-reading) copes with that, but thumbnails can be missing until the upload is finished. This order avoids
it:

```bash
rclone copy /path/to/library remote: --exclude "/.s3gallery/manifest.json"
```

```bash
rclone sync /path/to/library remote:
```

The first command uploads everything but the manifest and deletes nothing. The second one uploads the manifest and then
deletes what is no longer in the library. Do not run the indexer in between or during the upload.

If the cache is on another file system than the library, run the indexer again after a hard stop before uploading, or
add `--exclude "/.s3gallery/**.tmp"` to both commands. Otherwise an unfinished file is uploaded, too. That does no harm,
and the first upload after the next run deletes it again.

### Damaged packs

Every run compares the sizes of the files and repairs those that were cut off or are empty:

- A thumbnail pack or index file with another size than expected is written again under the same name. If the cache is
  lost, too, the photos of a damaged thumbnail pack are processed again.
- A preview pack is damaged if it ends before the last picture that is still in use. All its photos are processed again
  and get a new pack. If that has another name, the damaged one is deleted like other [old files](#old-files).
  A cut in a part that no photo uses is not noticed and does no harm.

The indexer does not read the content, as that would mean downloading everything from a remote. So it does not notice a
file that has the right size but wrong bytes. A program can check that with the hash in the name. To repair such a file,
delete it and run the indexer again.

### Which files are processed again

A photo or video counts as unchanged if path, size in bytes and modification time (in milliseconds) are the same as in
the previous run. The content is not compared. It is also processed again if

- `settings` has changed. The only exception are files that need no preview, neither before nor now, as long as the
  thumbnail size is the same;
- its preview pack is missing in the index folder or [damaged](#damaged-packs);
- it could not be read before, or was left out because it is no photo or video, and `--retry-failed` is given.

If a path is new, but size, time and extension match a known file, it counts as moved or copied and is not processed
again. If several files match, the name has to be the same, too.

A processed photo often results in the same thumbnail. Then its pack also stays the same, and only the index changes.

### Cache

The indexer keeps thumbnails and metadata in a database outside of the library (by default in `~/.cache/s3gallery`),
which is not part of this format. If it is lost, the indexer rebuilds it from the index folder: it takes over all items
that have a thumbnail and whose path, *size* and *modified* match the file, together with the thumbnail from the pack
and the reference to the preview. `settings` tells how the pictures were made; without it, or with another `version`,
nothing is taken over and all photos are processed again. Another program that writes this format has to fill in
`settings` truthfully or leave it empty.

## 8. Versions

| Version | Previews |
|---|---|
| 1 | One file per picture, `previews/<first two digits of hash>/<hash>.jpg`. There is no section 7 (*preview packs*). In an item, fields 16 to 18 are replaced by one `string`: the hash, or empty without a preview |
| 2 | Packs, as described here |

Everything else in the index file is the same in both versions. The indexer converts a folder of version 1 on the next
run, without the originals as long as its cache still exists. It deletes the single files at the end of that run, not
after 14 days. Version 2 got the field `settings` in the manifest later, without a new version number.

The number is in the manifest and in the index file. It is defined twice, as `Version` in `index/index.go` and as
`VERSION` in `S3Index.kt`. Both readers accept **only** exactly their own version, so users have to update the app
before a new version is published.

The version has to go up when an existing reader would misunderstand the data:

- a section or a field is added, removed, moved or gets another type;
- a value gets another meaning or unit;
- packs are no longer plain JPEG files one after the other, or have to be read in another way.

It can stay the same for

- new fields in the manifest;
- other picture sizes, qualities or limits;
- other rules for grouping pictures into packs, or for the date;
- more extensions for an existing type. The app shows an unknown type code as an image, so a new *code* needs a new
  version.

## 9. Limits

| What | Limit |
|---|---|
| Strings (library, folder, file and place names) | 65,535 bytes of UTF-8 each; the writer fails with longer ones |
| Entries per list | 50,000,000; readers treat more as a damaged file |
| Size of a pack, offsets and lengths in it | 4 GiB − 1 in the format, 2 GiB − 1 in the app, which reads them as signed numbers. Real packs are far smaller: at most 250 thumbnails, or 32 MiB plus one preview |
| Size of an original | 2⁶³ − 1 bytes |
| Times | milliseconds in 64 bits |
| Width, height, duration | 2³² − 1 in the format, 2³¹ − 1 in the app |
| `manifest.json` | the app reads at most 1 MiB |
| Pictures | the indexer makes no thumbnail for pictures of more than 400 million pixels |

The whole index is meant to be kept in memory. There is no way to load only a part of it.

## 10. A small reader in Python

It reads an index folder completely, needs nothing but Python, and saves the thumbnail and the preview of the newest
photo that has both.

```python
import gzip, hashlib, json, struct, sys
from datetime import datetime, timezone
from pathlib import Path

folder = Path(sys.argv[1])
manifest = json.loads((folder / "manifest.json").read_text("utf-8"))
packed = (folder / manifest["index"]).read_bytes()
assert len(packed) == manifest["index_size"], "incomplete index file"
assert hashlib.sha256(packed).hexdigest()[:16] in manifest["index"], "damaged index file"
data, pos = gzip.decompress(packed), 0


def num(fmt):  # one value, or a tuple of several
    global pos
    values = struct.unpack_from(">" + fmt, data, pos)
    pos += struct.calcsize(">" + fmt)
    return values if len(values) > 1 else values[0]


def text():
    global pos
    length = num("H")
    pos += length
    return data[pos - length:pos].decode("utf-8")


def read_list(entry):
    return [entry() for _ in range(num("I"))]


def pack():
    return text(), *num("II")  # name, size, count


FIELDS = ("size modified taken width height type duration place latitude longitude "
          "pack offset length preview_pack preview_offset preview_length red green blue").split()


def item():
    folder_number, name = num("I"), text()
    path = f"{dirs[folder_number]}/{name}".lstrip("/")
    return {"path": path, **dict(zip(FIELDS, num("qqqIIBIiffiIIiIIBBB")))}


def picture(packs, number, offset, length):
    with open(folder / packs[number][0], "rb") as f:  # on a remote: a range request
        f.seek(offset)
        return f.read(length)


assert num("I") == 0x53334958, "not an index file"
assert num("I") == 2, "unknown version"
library, dirs, places = text(), read_list(text), read_list(text)
packs, preview_packs, items = read_list(pack), read_list(pack), read_list(item)
assert pos == len(data), "data after the last item"

print("dirs         ", dirs)
print("places       ", places)
for p in packs:
    print("pack         ", *p)
for p in preview_packs:
    print("preview pack ", *p)
for i in items:
    taken = datetime.fromtimestamp(i["taken"] / 1000, timezone.utc)
    print(f"{taken:%Y-%m-%d %H:%M:%S}  type {i['type']}  {i['width']}x{i['height']}  {i['duration']} s  "
          f"place {i['place']}  thumbnail {i['pack']}/{i['offset']}/{i['length']}  "
          f"preview {i['preview_pack']}/{i['preview_offset']}/{i['preview_length']}  {i['path']}")

both = next((i for i in items if i["length"] and i["preview_length"]), None)
if both:
    Path("thumbnail.jpg").write_bytes(picture(packs, both["pack"], both["offset"], both["length"]))
    Path("preview.jpg").write_bytes(
        picture(preview_packs, both["preview_pack"], both["preview_offset"], both["preview_length"]))
```

The output for a library with nine generated files (`python3 read_index.py /path/to/library/.s3gallery`). The times
are in UTC, the indexer ran in the time zone CET/CEST:

```text
dirs          ['2024/Phone', '2024/Lake', '', 'Scans']
places        ['Luzern, Lucerne, CH']
pack          packs/2024-03-b99f6229ca7b9023.pack 7908 2
pack          packs/2024-05-4dc85f6ba2b5434d.pack 18930 3
pack          packs/2024-07-1e1f90087acfc87d.pack 12747 3
preview pack  previews/6382e7881e6a6110.pack 280208 2
2024-07-01 15:00:00  type 2  300x200  0 s  place -1  thumbnail 2/9835/2912  preview -1/0/0  2024/Phone/wave.gif
2024-07-01 14:00:00  type 0  0x0  0 s  place -1  thumbnail -1/9835/0  preview -1/0/0  2024/Phone/broken.jpg
2024-07-01 12:00:00  type 0  1200x1000  0 s  place -1  thumbnail 2/4597/5238  preview 0/0/31199  Scans/letter.tif
2024-07-01 12:00:00  type 0  1000x700  0 s  place -1  thumbnail 2/0/4597  preview -1/0/0  cover.jpg
2024-05-02 08:00:00  type 1  640x360  3 s  place -1  thumbnail 1/9679/9251  preview -1/0/0  2024/Lake/clip.mp4
2024-05-01 12:31:00  type 0  800x600  0 s  place -1  thumbnail 1/4704/4975  preview -1/0/0  2024/Lake/IMG_0002.jpg
2024-05-01 12:30:00  type 0  2000x3000  0 s  place 0  thumbnail 1/0/4704  preview 0/31199/249009  2024/Lake/IMG_0001.jpg
2024-03-15 11:00:00  type 0  900x1200  0 s  place -1  thumbnail 0/3525/4383  preview -1/0/0  2024/Phone/IMG-20240315-WA0003.jpg
2024-03-02 09:15:00  type 0  1080x2000  0 s  place -1  thumbnail 0/0/3525  preview -1/0/0  2024/Phone/Screenshot_20240302-101500.png
```

Some things to see here: `IMG_0001.jpg` is stored as 3000×2000 pixels with an EXIF rotation. The EXIF date of
`IMG_0002.jpg` is 14:31 local time. `IMG-20240315-WA0003.jpg` has only a date in its name, so its time is 12:00 local
time. `cover.jpg`, `letter.tif` and `wave.gif` have no date at all and use the modification time. `letter.tif` has a
preview because of its format, and `broken.jpg` could not be read.

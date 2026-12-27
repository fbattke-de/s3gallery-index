# s3gallery-index

Prepares a photo library for [S3 Gallery](https://github.com/fbattke-de/s3gallery), an Android gallery that shows
photos straight from an S3 bucket encrypted with [rclone](https://rclone.org) crypt.

It is a command line program for Linux. It reads your photos and videos and writes a hidden folder `.s3gallery` into the
library, with:

- an index: dates, sizes, folders, and the nearest town for photos with GPS data (looked up offline)
- thumbnails, about 12 KB per photo
- screen-sized versions of large photos and of formats a phone cannot open

Photos are only read, never changed. The folder needs roughly 10 to 15 % of the size of the library.

## Install

With [Go](https://go.dev/dl/) 1.27.5 or newer:

    go install github.com/fbattke-de/s3gallery-index@latest

HEIC, RAW and videos also need these tools, some DNG files such as panoramas ImageMagick (Debian and Ubuntu):

    sudo apt install ffmpeg libimage-exiftool-perl libheif-examples libheif-plugin-libde265 imagemagick

## Use

    s3gallery-index --library ~/Pictures
    rclone sync ~/Pictures my-encrypted-remote:

`my-encrypted-remote:` is the crypt remote from your `rclone.conf`. Note that `rclone sync` deletes files on the remote
that are not in the local folder.

Run both commands again after adding photos. Only new and changed files are processed.

- **Try it first:** `--only 2024/` indexes a single folder.
- **Stop at any time:** press Ctrl+C, the next run continues.
- **Damaged files:** files in `.s3gallery` that are missing or were cut off, for example by a power failure, are repaired by
  the next run.
- **Not a photo or video:** a file that can't be read is checked by its content. If it only has the name of a photo, such as
  a text called `notes.jpg`, it is left out and named at the end of the run. Damaged photos stay in the index, without a
  thumbnail.
- **Leave files out:** `--exclude 'pattern'`. Use the same patterns as in your sync, or the app lists files that are not
  on S3.
- **Use less of the computer:** `--jobs 2` and `--memory 1000` (MB).
- **No local copy:** `--library my-encrypted-remote:` works directly on the remote, but downloads every photo once. A
  later `rclone sync` from a computer then needs `--exclude "/.s3gallery/**"`.

`s3gallery-index -h` lists all options. The working state is in `~/.cache/s3gallery` and is rebuilt if it gets lost.

## Privacy

The program contacts no service except the rclone remote you give it. The files in a local `.s3gallery` folder are not
encrypted; rclone encrypts them during the upload, like your photos.

## License

[GPL-3.0](LICENSE). Uses [rclone](https://github.com/rclone/rclone) (MIT) and place names from
[GeoNames](https://www.geonames.org) (CC BY 4.0).

This is [soypat/fat](https://github.com/soypat/fat) at commit 5ab689f (after
v0.2.1), without its tests, its build tags' files and the tables for code pages
it does not use, and with these corrections:

- Long names may have characters such as `일` or `한`, whose low byte is that of a
  forbidden ASCII character, and `+ , ; = [ ]`.
- Names outside the Basic Multilingual Plane, such as emoji, are read correctly
  from FAT volumes, and long names may take 765 bytes of UTF-8.
- Stat returns a name as it is stored, not as it was asked for.
- Files and directories get the time of the change.
- A file on a FAT volume ends at 4 GiB - 1 instead of wrapping.
- Writing to a file on a FAT32 volume no longer clears the upper half of its
  first cluster's number, which lost files beyond cluster 65535.
- A damaged long name entry no longer causes a panic.
- A volume whose FAT is too small for its clusters is refused.
- Formatting writes the label of a FAT32 volume, tells it its place on a
  partitioned disk and can align the data area.
- FS has Space.

Once the library has them, import it instead.

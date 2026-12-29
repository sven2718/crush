Create or overwrite a file with given content; auto-creates parent dirs. Cannot append. When overwriting an existing file, its line-ending style (CRLF/LF, per `.gitattributes` or the bytes on disk) is preserved. Read the file first to avoid conflicts. For surgical changes use edit.

<staleness_advisory>
Writes always apply. If the file changed on disk since this session
last viewed it (or was never viewed at all), the result includes a
note saying so; consider a git diff sanity check before building on
top of it.
</staleness_advisory>

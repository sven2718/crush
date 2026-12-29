Edit a file by exact find-and-replace; can also create or delete content. For several changes to one file, pass `edits` instead of old_string/new_string: they apply in order and all-or-nothing, so if any fails nothing is written. The file's line-ending style (CRLF/LF, per `.gitattributes` or the bytes on disk) is preserved on write. If old_string differs from the file only in whitespace, the matching lines are still edited and new_string is re-indented to the file's style; the response says when this happened, so verify the result.

<exact_match>
old_string must match the file's content character for character
apart from leading/trailing whitespace on each line:

- Every blank line and newline
- Comment spacing (`// comment` vs `//comment`)

Whitespace-only mismatches are auto-corrected (the response says so
when this happens); anything else fails with "old_string not found".
Recovery: view the file again and copy the exact text rather than
reconstructing it from memory.
</exact_match>

<uniqueness>
When replace_all is false (the default), old_string must uniquely
identify ONE target location. Include 3-5 lines of surrounding
context to disambiguate. If the snippet really appears multiple
times and you want to touch all of them, set replace_all=true
deliberately.
</uniqueness>

<sequencing>
Each edit's old_string matches against the file content AFTER all
earlier edits in the batch have applied. Plan accordingly: if edit 1
changes "foo" to "bar", edit 2's old_string can no longer mention
"foo". When in doubt, include MORE surrounding context per edit
rather than less - it's much harder for a downstream edit to break
a long unique match than a short one.
</sequencing>

<partial_success>
If some edits fail (old_string not found, ambiguous match, etc.), none
of the edits are written. The response identifies failed edits with the
index and error message; retry the whole batch with corrected context
after viewing the file again. Edits after a failed one may fail only
because the earlier edit did not apply.
</partial_success>

<special_cases>
- Create file: file_path + new_string, leave old_string empty.
- Delete content: file_path + old_string, leave new_string empty.
- Batch: pass `edits` with old_string/new_string pairs; do not also
  pass the top-level old_string/new_string/replace_all fields.
- Staleness is advisory, not a gate: edits always apply. If the file
  changed on disk since this session last viewed it (or was never
  viewed at all), the result includes a note suggesting a git diff
  sanity check.
</special_cases>

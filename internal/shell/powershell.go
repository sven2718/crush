package shell

// MaxPowerShellScriptChars is the largest script the powershell tool will
// send through -EncodedCommand. The whole process command line must fit in
// the Win32 CreateProcess limit of 32767 characters; 12000 UTF-16 code
// units encode to 24000 bytes, or exactly 32000 base64 characters, leaving
// comfortable headroom for the executable path and flags. Longer scripts
// should be written to a .ps1 file and invoked by path.
const MaxPowerShellScriptChars = 12000

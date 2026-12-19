Set fso = CreateObject("Scripting.FileSystemObject")
Set sh = CreateObject("WScript.Shell")
dir = fso.GetParentFolderName(WScript.ScriptFullName)
logFile = sh.ExpandEnvironmentStrings("%USERPROFILE%\.pigo\gateway.log")
sh.Run """" & dir & "\pigo.exe"" gateway --log """ & logFile & """", 0, False

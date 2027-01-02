# Windows 旧清单使用 CRLF。只去掉行尾 CR，不修改用于双端比对的原件。
{ sub(/\r$/, "") }
$2 == name {
    if (NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-f]+$/) invalid = 1
    digest = $1
    count++
}
END {
    if (invalid || count != 1) {
        print "expected one valid SHA-256 entry for " name ", found " (count + 0) > "/dev/stderr"
        exit 1
    }
    print digest "  " name
}

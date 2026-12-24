# Use OpenSSL's own build.info resolver and Perl generators. Compilation,
# archiving, linking and installation belong to Bazel.
use strict;
use warnings;
use Config;
use Cwd qw(abs_path);
use File::Basename qw(dirname);
use File::Path qw(make_path);
use File::Spec;
use File::Temp qw(tempdir);
use JSON::PP;

my ($source, $platform, $output, $compiler, $compiler_flags) = @ARGV;
$compiler_flags = 'Bazel' unless defined $compiler_flags && length $compiler_flags;
my $src = abs_path($source);
my $perl = abs_path($^X);
my $windows = $platform eq 'mingw64';
my $darwin = $platform =~ /^darwin/;
my $mswin = $^O eq 'MSWin32';
my $dir = tempdir(CLEANUP => 1);
$output = abs_path($output) if defined $output;

sub posix_path {
    my ($p) = @_;
    $p =~ s{\\}{/}g;
    return $p;
}

sub native_path {
    my ($p) = @_;
    $p =~ s{/}{\\}g if $mswin;
    return $p;
}

# Perlasm probes the assembler through CC. Preserve argv[0] for clang,
# which can be a symlink to the LLVM multicall driver.
my @cc_cmd = (defined $compiler ? File::Spec->rel2abs($compiler) : 'cc');
push @cc_cmd, '-target', 'x86_64-w64-windows-gnu'
    if $windows && $cc_cmd[0] =~ /clang(?:\.exe)?$/i;
if ($mswin) {
    # Native Win32 Perl runs OpenSSL's compiler/assembler probes through cmd.exe
    # without MSYS2 path translation, so rewrite /dev/null arguments to NUL.
    my $cc_pl = native_path("$dir/_cc.pl");
    open my $fh, '>', $cc_pl or die "$cc_pl: $!";
    print $fh <<'EOF';
use strict;
use warnings;
my $n = shift @ARGV;
my @cmd = splice(@ARGV, 0, $n);
@ARGV = map { $_ eq '/dev/null' ? 'NUL' : $_ } @ARGV;
my $rc = system(@cmd, @ARGV);
exit($rc == -1 ? 1 : ($rc >> 8));
EOF
    close $fh or die "$cc_pl: $!";
    my $cc_cmd = native_path("$dir/_cc.cmd");
    my $perl_win = native_path($perl);
    my @cmd_win = map { '"' . native_path($_) . '"' } @cc_cmd;
    open my $bfh, '>:raw', $cc_cmd or die "$cc_cmd: $!";
    print $bfh "\@echo off\r\n\"$perl_win\" \"$cc_pl\" "
        . scalar(@cc_cmd) . " @cmd_win %*\r\n";
    close $bfh or die "$cc_cmd: $!";
    $ENV{CC} = '.\\_cc.cmd';
    # Configure's unix-checker.pm rejects File::Spec::Win32 backslash paths for
    # mingw64 because it assumes GNU make; we only consume configdata.pm.
    $ENV{CONFIGURE_CHECKER_WARN} = 1;
} else {
    $ENV{CC} = join(' ', @cc_cmd);
}
# Bazel may launch a relocatable Perl with relative module search paths.
@INC = map { abs_path($_) || $_ } @INC;
# portable-perl omits Pod::Usage, which configdata.pm loads at compile time for --help.
if (!eval { require Pod::Usage; 1 }) {
    make_path("$dir/Pod");
    open my $fh, '>', "$dir/Pod/Usage.pm" or die "Pod/Usage.pm: $!";
    print $fh "package Pod::Usage;\nsub import {}\n1;\n";
    close $fh;
    unshift @INC, $dir;
    $ENV{PERL5LIB} = defined $ENV{PERL5LIB} ? "$dir$Config{path_sep}$ENV{PERL5LIB}" : $dir;
}
chdir $dir or die "$dir: $!";
$ENV{SOURCE_DATE_EPOCH} = 0;
# Authoritative OpenSSL feature flags and exclusions (no-idea, no-mdc2, no-rc5, no-ssl3,
# no-gost, no-zlib/zlib-dynamic, no-uplink) driving both _codegen headers and update.py -> sources.bzl.
my @options = qw(no-docs no-tests no-idea no-mdc2 no-rc5 shared no-ssl3
                 no-gost no-filenames --libdir=lib --prefix=/invalid/runtime/path);
push @options, $windows ? qw(no-zlib no-uplink) : 'zlib-dynamic';
{
    open my $save, '>&', \*STDOUT or die $!;
    open STDOUT, '>&', \*STDERR or die $!;
    system($perl, "$src/Configure", $platform, @options) == 0 or die "Configure failed";
    open STDOUT, '>&', $save or die $!;
}
require './configdata.pm';
our (%unified_info, %config, %target);
configdata->import();

my $src_posix = posix_path($src);
my $sourcedir_posix = posix_path($config{sourcedir} // '');
my $re_src = $mswin ? qr/^\Q$src_posix\E\//i : qr/^\Q$src_posix\E\//;
my $re_sourcedir = $mswin ? qr/^\Q$sourcedir_posix\E\//i : qr/^\Q$sourcedir_posix\E\//;
my (%sources, %defines, %generated);
my @modules = map { posix_path($_) }
              grep { !m{^test[/\\]} && !$unified_info{attributes}{modules}{$_}{noinst} }
              @{$unified_info{modules}};
for my $unit ('libcrypto', 'libssl', 'apps/openssl', 'apps/libapps.a',
              'providers/libdefault.a', 'providers/libcommon.a',
              'providers/liblegacy.a', @modules) {
    my $key = native_path($unit);
    my $objects = $unified_info{shared_sources}{$key} // $unified_info{sources}{$key};
    for my $obj (grep { /\.o$/ } @$objects) {
        for my $raw (@{$unified_info{sources}{$obj}}) {
            my $file = posix_path($raw);
            $file =~ s/$re_src//;
            $file =~ s/$re_sourcedir//;
            $generated{$file} = $raw if exists $unified_info{generate}{$raw};
            push @{$sources{$unit}}, $file;
        }
    }
    $defines{$unit} = $unified_info{defines}{$key} // [];
}
for my $raw (keys %{$unified_info{generate}}) {
    $generated{posix_path($raw)} = $raw if $raw =~ /\.h$/;
}
if (!defined $output) {
    print JSON::PP->new->canonical->encode({
        sources => \%sources, defines => \%defines, generated => [sort keys %generated],
    });
    exit;
}

sub emit {
    my ($file, @args) = @_;
    make_path(dirname($file));
    open my $in, '-|', $perl, @args or die $!;
    open my $out, '>', $file or die "$file: $!";
    print $out $_ while <$in>;
    close $in or die "Failed to generate $file";
}
for my $file (sort keys %generated) {
    next if $file eq 'include/openssl/configuration.h'; # written by Configure
    my $raw = $generated{$file};
    my ($script) = @{$unified_info{generate}{$raw}};
    make_path(dirname($file));
    if ($file =~ /\.[sS]$/) {
        system($perl, $script, $target{perlasm_scheme}, $file) == 0 or die $file;
    } elsif ($file eq 'crypto/buildinf.h') {
        emit($file, $script, $compiler_flags, $platform);
    } elsif ($file =~ m{^apps/progs\.([ch])$}) {
        emit($file, $script, '-' . uc($1), native_path('apps/openssl'));
    } else {
        my @modules = ('-I.', '-Mconfigdata');
        push @modules, "-I$src/util/perl", '-MOpenSSL::paramnames'
            if $file =~ /(?:core_names|param_names|params_idx)\./;
        push @modules, "-I$src/providers/common/der", '-Moids_to_c'
            if $file =~ m{^providers/common/};
        emit($file, @modules, "$src/util/dofile.pl", '-oMakefile', $script);
    }
}
if ($windows) {
    for my $name (qw(libcrypto libssl providers/legacy apps/openssl)) {
        $generated{"$name.rc"} = 1;
        emit("$name.rc", "$src/util/mkrc.pl", File::Basename::basename($name));
    }
}
unless ($darwin) {
    for my $name ('libcrypto', 'libssl', @modules) {
        my ($type, $ordinals) = $name =~ m{^([^/]+)/} ? ('dso', $1) : ('lib', $name);
        my @version = $type eq 'lib' ? ('--version', $config{version}) : ();
        my $map = $name . ($windows ? '.def' : '.ld');
        $generated{$map} = 1;
        emit($map, "$src/util/mkdef.pl",
             @version, '--type', $type, '--ordinals', "$src/util/$ordinals.num",
             '--name', $name, '--OS', $windows ? 'mingw' : 'linux');
    }
}

my $sourcedir = $config{sourcedir};
my $src_native = native_path($src);
for my $file (sort keys %generated) {
    make_path(dirname("$output/$file"));
    open my $in, '<:raw', $file or die "$file: $!";
    open my $out, '>:raw', "$output/$file" or die "$output/$file: $!";
    while (my $line = <$in>) {
        $line =~ s/\r\n/\n/g if $mswin;
        if ($line =~ /Generated by (?:Makefile|configdata\.pm) from /) {
            if (defined $sourcedir && length $sourcedir) {
                $mswin ? ($line =~ s{\Q$sourcedir\E[\\/]}{}gi) : ($line =~ s{\Q$sourcedir\E[\\/]}{}g);
            }
            $mswin ? ($line =~ s{\Q$src\E[\\/]}{}gi) : ($line =~ s{\Q$src\E[\\/]}{}g);
            if ($src_native ne $src) {
                $mswin ? ($line =~ s{\Q$src_native\E[\\/]}{}gi) : ($line =~ s{\Q$src_native\E[\\/]}{}g);
            }
        }
        print $out $line;
    }
    close $in or die "$file: $!";
    close $out or die "$output/$file: $!";
}

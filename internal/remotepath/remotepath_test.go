package remotepath

import "testing"

func TestDrive(t *testing.T) {
	for in, want := range map[string]string{
		`C:\x`: "C:", "C:/x": "C:", "/C:/x": "C:", "/c:": "C:", "C:": "C:", `/C:\x`: "C:",
		"C:rel": "", "/srv/app": "", "a:b": "", "": "", "/": "", "1:/x": "",
	} {
		if got := Drive(in); got != want {
			t.Errorf("Drive(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestToSFTP(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\Ann Lee\proj`: "/C:/Users/Ann Lee/proj",
		"c:/x/":                 "/C:/x",
		"/c:/Users/../../x":     "/C:/x",
		"/srv/app":              "/srv/app",
		"C:":                    "/C:",
		"/C:/":                  "/C:",
		"C:rel":                 "C:rel",
	} {
		if got := ToSFTP(in); got != want {
			t.Errorf("ToSFTP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/a/../b/": "/srv/b",
		`C:\a\..\b`:    "/C:/b",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWithin(t *testing.T) {
	for _, c := range []struct {
		p, dir string
		want   bool
	}{
		{"/C:/Users/ecs/proj/src", "/c:/users/ecs/PROJ", true},
		{`c:\users\ecs\proj\src`, "/C:/Users/ecs/proj", true},
		{"/C:/Users/ecs/proj", "/C:/Users/ecs/proj", true},
		{"/C:/Users/ecs/project2", "/C:/Users/ecs/proj", false},
		{"/D:/x", "/C:/", false},
		{"/C:/x", "/C:/", true},
		{"/C:/../D:/x", "/C:/", true},
		{"/srv/App", "/srv/app", false},
		{"/srv/app/x", "/srv/app", true},
		{"/srv/appx", "/srv/app", false},
		{"/anything", "/", true},
		{"/srv/app", "/C:/", false},
	} {
		if got := Within(c.p, c.dir); got != c.want {
			t.Errorf("Within(%q, %q) = %v, want %v", c.p, c.dir, got, c.want)
		}
	}
}

func TestDisplay(t *testing.T) {
	for in, want := range map[string]string{
		"/C:/Users/ecs": `C:\Users\ecs`,
		"/C:":           `C:\`,
		"/srv":          "/srv",
		"C:rel":         "C:rel",
	} {
		if got := Display(in); got != want {
			t.Errorf("Display(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExpandHome(t *testing.T) {
	for _, c := range []struct {
		p, home, want string
		ok            bool
	}{
		{`~\proj`, "/C:/Users/ecs", "/C:/Users/ecs/proj", true},
		{"~/proj/a", "/C:/Users/ecs", "/C:/Users/ecs/proj/a", true},
		{"~", "/C:/Users/ecs", "/C:/Users/ecs", true},
		{"~/proj", "/home/ecs", "/home/ecs/proj", true},
		{"~", "/home/ecs", "/home/ecs", true},
		{"/srv/x", "/home/ecs", "/srv/x", false},
		{"~other", "/home/ecs", "~other", false},
	} {
		got, ok := ExpandHome(c.p, c.home)
		if got != c.want || ok != c.ok {
			t.Errorf("ExpandHome(%q, %q) = %q, %v; want %q, %v", c.p, c.home, got, ok, c.want, c.ok)
		}
	}
}

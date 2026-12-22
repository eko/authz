<p align="center">
  <img height="125" alt="Fiber Schema" src="https://raw.githubusercontent.com/gofiber/schema/main/.github/logo-dark.svg#gh-dark-mode-only" />
  <img height="125" alt="Fiber Schema" src="https://raw.githubusercontent.com/gofiber/schema/main/.github/logo.svg#gh-light-mode-only" />
</p>

# gofiber/schema

Package gofiber/schema converts structs to and from form values.

Per-commit benchmark charts: <https://gofiber.github.io/schema/benchmarks/>

## Example

Here's a quick example: we parse POST form values and then decode them into a struct:

```go
// Set a Decoder instance as a package global, because it caches
// meta-data about structs, and an instance can be shared safely.
var decoder = schema.NewDecoder()

type Person struct {
    Name  string
    Phone string
}

func MyHandler(w http.ResponseWriter, r *http.Request) {
    err := r.ParseForm()
    if err != nil {
        // Handle error
    }

    var person Person

    // r.PostForm is a map of our POST form values
    err = decoder.Decode(&person, r.PostForm)
    if err != nil {
        // Handle error
    }

    // Do something with person.Name or person.Phone
}
```

Conversely, contents of a struct can be encoded into form values. Here's a variant of the previous example using the Encoder:

```go
var encoder = schema.NewEncoder()

func MyHttpRequest() {
    person := Person{"Jane Doe", "555-5555"}
    form := url.Values{}

    err := encoder.Encode(person, form)

    if err != nil {
        // Handle error
    }

    // Use form values, for example, with an http client
    client := new(http.Client)
    res, err := client.PostForm("http://my-api.test", form)
}

```

To define custom names for fields, use a struct tag "schema". To not populate certain fields, use a dash for the name and it will be ignored:

```go
type Person struct {
    Name  string `schema:"name,required"`  // custom name, must be supplied
    Phone string `schema:"phone"`          // custom name
    Admin bool   `schema:"-"`              // this field is never set
}
```

A `required` field of a struct in a slice is required of each element that a key names, as `phones.1.label` names `phones.1`: with a required `number` in `Phones []Phone`, `phones.1.label=home` alone is refused, as `phones.1.number` is missing. An element that no key names, such as `phones.0` there, is not checked. A required slice that leads back to its element's own struct, such as `Kids []Tree` in `Tree`, would require an element of its own in each element, without end, so it is required only of the destination.

The supported field types in the struct are:

* bool
* float variants (float32, float64)
* int variants (int, int8, int16, int32, int64)
* string
* uint variants (uint, uint8, uint16, uint32, uint64)
* struct
* a type with a registered converter or an `encoding.TextUnmarshaler` implementation, whatever its kind, such as `net.IP` or a map type (an array type with only a converter, no `encoding.TextUnmarshaler`, needs a supported element type too)
* a pointer to one of the above types
* a slice or a pointer to a slice of one of the above types
* a map with string keys whose values are one of the non-struct types above, a type with a registered converter or an `encoding.TextUnmarshaler` implementation, or a pointer or slice of those (see below)

Unsupported types are simply ignored, however custom types can be registered to be converted.

### Custom converters

`RegisterConverter` takes a `func(string) reflect.Value` that returns an invalid `reflect.Value` when the input does not convert. The decoder then reports a `ConversionError` without saying why. To report the reason, register a `func(string) (reflect.Value, error)` with `RegisterConverterE` instead: a non-nil error fails the conversion and is kept as the error's `Err`, so the message ends in its text, as it does for a failing `encoding.TextUnmarshaler`. `ConversionError` unwraps to `Err`, so `errors.Is` and `errors.As` reach it.

```go
decoder.RegisterConverterE(Level(0), func(s string) (reflect.Value, error) {
    n, err := strconv.Atoi(s)
    if err != nil {
        return reflect.Value{}, fmt.Errorf("level: %w", err)
    }
    return reflect.ValueOf(Level(n)), nil
})
// "level=high" fails with:
// schema: error converting value for "level". Details: level: strconv.Atoi: parsing "high": invalid syntax
```

A type has at most one converter: registering one of either kind replaces the other. A registered converter takes priority over the type's `encoding.TextUnmarshaler` implementation, for a single value and for each element of a slice alike.

A struct type with a converter or an `encoding.TextUnmarshaler` implementation is decoded as a whole from its field's own key, and so is a multipart file field: a key below one, such as `link.host` or `avatar.filename`, is an unknown key. A `*multipart.FileHeader` field takes the first file of its key, as `FormFile` does, and a slice of them takes all. In a slice field, a struct with a converter or an `encoding.TextUnmarshaler` implementation, or an array of structs that unmarshals itself, is decoded from the key naming its index, such as `emails.0`, while a slice of any other type that unmarshals itself, such as `[]net.IP`, is decoded from the field's own key, an element per value. A slice type with a converter or an `encoding.TextUnmarshaler` implementation of its own is decoded as a whole from the field's own key too, even a slice of structs: a key below one, such as `recipients.0.address`, is an unknown key.

### Map fields

A map field is filled from keys of the form `<field>.<key>`, one map entry per key:

```go
type Filter struct {
    Attributes map[string]string   `schema:"attributes"` // attributes.colour=red
    Tags       map[string][]string `schema:"tags"`       // tags.size=m&tags.size=l
    Limits     map[string]int      `schema:"limits"`     // limits.max=10
}
```

The field name matches case-insensitively like any other field, while the key is kept exactly as sent, and everything after the field name is the key (`attributes.a.b` gives the key `a.b`). Each value is decoded as a field of the map's value type would be, so a single-value map takes the last of several values. For a plain built-in value type (a string, bool or number), an empty value adds no entry unless `ZeroEmpty` is set; any other value type, such as a slice, a pointer or a type with a converter or `encoding.TextUnmarshaler`, gets an entry decoded from the empty value as such a field would be. A map is allocated on first use and entries are added to an existing one. A map type with a registered converter or an `encoding.TextUnmarshaler` implementation is decoded as a whole from the field's own key instead.

## Decoding Key/Value Pairs

When values arrive one key/value pair at a time, as a parsed query string's do, `DecodeValues` decodes the pairs without first building the map `Decode` takes:

```go
keys := []string{"name", "phone", "phone"}
values := []string{"Jane Doe", "555-5555", "555-0100"}

err := decoder.DecodeValues(&person, keys, values)
```

`values[i]` is a value of the key `keys[i]`, and a key given more than once has all of its values in the order given, as it would in the map. The two slices must be the same length.

Multipart files go in as a last argument, as for `Decode`, and decode in the same pass, so a file fills a required file field, while an empty list of files, like a key with no values, leaves it missing. A map has no order, so the files' keys decode first and in sorted order: of the keys that name one file field, such as `Avatar` and `avatar`, the last in that order wins, here `avatar`, and a slice field gets that key's files only, as a text slice gets the values of the last of its keys. A file's key replaces the values a pair gives it, as in `Decode`.

## Exact Names

By default a key names a field in any case, and a promoted field also through the name of the struct it is embedded in (`Embedded.name`). With `ExactNames(true)`, a field with a name in its tag matches only that name as written, joined by dots for nested fields (`auth.token`, `items.0.token`, `meta.key`), a promoted field only its own name, and a slice index only in plain digits (`items.0`, not `items.00`). A field without a name in its tag still matches its Go name in any case. A key in another spelling, such as `Token` for a field tagged `token`, names no field: it is an unknown key, reported unless `IgnoreUnknownKeys` is set, and it fills no required field. A field shadows an embedded struct of its name: with a field tagged `auth` beside an embedded `Auth`, `auth.other` is an unknown key.

## Limits

Keys usually come from a client, so the decoder bounds what they can make it allocate: a key may name at most 64 fields, and a slice index may be at most 1000 (or `MaxSize`, if lower). One call may also allocate at most 8 MiB in all for the values behind nil pointers on its keys' paths, for the slices it grows, counting the capacity each growth reserves (for an array the call grew before, the capacity it adds), and for the slices of a plain built-in type (a string, bool or number) it decodes from values, counting an element for each value and, but for strings, for each comma in one; when empty items, dropped without `ZeroEmpty`, leave at least half of those elements, and more than 4 KiB, unfilled, the items kept are copied to a slice of their own and count again. Any other slice decoded from values grows as they are accepted, and each growth counts too, as does the value behind each pointer element. Setting defaults in the structs reached through a pointer counts as well, since keys choose how many of them there are: the value behind a nil embedded pointer, and the slice or pointer a `default` sets. That goes for every such struct, also one that was in the destination before the call, as one filled from the same request by another decoder is the client's choice too: a destination the caller built gets at most the budget's worth of such defaults. The first of these the budget refuses is reported as `default-<field>`; the walk then follows no further pointer and allocates nothing more behind one, though it still sets the defaults that allocate nothing there, and all of the destination's own, which are never counted. What the defaults of the slice elements the decoder makes allocate counts too, each allocation as at least 64 bytes, toward the key that names them, which is refused if they do not fit, and each slice holding them by value that a call grows counts about 210 bytes once. What a map value allocates, the value behind a pointer or a slice's array, counts as it would for a field, but a map's own storage, which holds its keys and the values themselves, and file fields are not counted. A slice element whose struct has required fields counts about 120 bytes more once a key names it, and each required key reported missing in one about 130 bytes beyond its length: past the budget the rest of those go unreported, though a call that misses one still returns an error. Every slice a call grows by index grows geometrically where the budget allows, also one in a slice element: a field of the destination from its first growth, any other slice from its second, its first growing it to exactly the index plus one. A key past a limit is not decoded and is reported under its own name in the returned `MultiError`, also when `IgnoreUnknownKeys` is set, though what it allocated on its way stays: a nil pointer on its path, or one to the slice it decodes, can be left pointing to a zero value, and a slice on its path left grown. What a key allocates counts even when the key then fails or is refused, so it can leave later keys in the call without room.

## Setting Defaults

It is possible to set default values when encoding/decoding by using the `default` tag option. The value of `default` is applied when a field has a zero value, a pointer has a nil value, or a slice is empty.

```go
type Person struct {
    Phone string `schema:"phone,default:+123456"`          // custom name
    Age int     `schema:"age,default:21"`
	Admin bool    `schema:"admin,default:false"`
	Balance float64 `schema:"balance,default:10.0"`
    Friends []string `schema:friends,default:john|bob`
}
```

The `default` tag option is supported for the following types:

* bool
* float variants (float32, float64)
* int variants (int, int8, int16, int32, int64)
* uint variants (uint, uint8, uint16, uint32, uint64)
* string
* a slice of the above types. As shown in the example above, `|` should be used to separate between slice items. 
* a pointer to one of the above types (pointer to slice and slice of pointers are not supported).

> [!NOTE]  
> The default is applied only when the field's key is missing from the source. A key that names the field, in any spelling the decoder accepts, keeps its decoded value even if it is the zero value: `balance=0.0` leaves `Balance` at `0`, and so does `Balance=0.0`. This also holds for fields promoted from an embedded struct, with or without the struct's name in the key, and for fields behind a pointer. Use a pointer only when the handler itself needs to tell "not sent" from "sent as zero" after decoding.

The elements of a slice of structs that the decoder makes take their defaults when a key first names them, before the keys below them are decoded, and have their embedded pointers allocated: the element `lines.2.sku` names, and a nil pointer element a key names. An element no key names, such as one an index above leaves in between, stays zero, as one key can add a thousand of them. A value a key sends then replaces the default, the zero value included, so `lines.0.qty=0` leaves `Qty` at `0`. An empty value, which sets nothing unless `ZeroEmpty` is set, leaves the default in an element, where a key that names a field of the destination holds its default back. The elements the caller's slice held before keep what they hold, a nil pointer element no key names stays nil, an element that decodes itself is set whole by its key, and no struct behind a pointer in an element is walked. What the defaults allocate in an element counts toward the per-call budget, each allocation as at least 64 bytes, and a key whose element has no room for them is refused.

<!-- skip-docs -->
## ☕ Supporters

Fiber is an open-source project that runs on donations to pay the bills, e.g., our domain name, hosting, and serverless infrastructure. If you want to support Fiber, please become a [GitHub Sponsor](https://github.com/sponsors/gofiber).

<p align="center">
  <a href="https://www.coderabbit.ai/?utm_source=gofiber&utm_medium=sponsor&utm_content=readme">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://www.coderabbit.ai/images/logo-dark.svg">
      <img width="280" height="52" alt="CodeRabbit" src="https://www.coderabbit.ai/images/logo-orange.svg">
    </picture>
  </a>
</p>
<p align="center">
  <a href="https://blacksmith.sh/?utm_source=gofiber&utm_medium=sponsor&utm_content=readme">
    <img width="280" height="96" alt="Blacksmith" src="https://raw.githubusercontent.com/gofiber/.github/main/assets/sponsors/blacksmith.png">
  </a>
</p>
<p align="center">
  <sub><b>Tool Sponsors</b> - supporting Fiber with free IDE licenses and AI credits</sub>
</p>
<p align="center">
  <a href="https://www.jetbrains.com/?from=gofiber" title="JetBrains - IDE licenses"><img width="36" height="36" alt="JetBrains" src="https://github.com/JetBrains.png?size=72"></a>
  &nbsp;
  <a href="https://openai.com/?utm_source=gofiber&utm_medium=sponsor&utm_content=readme" title="OpenAI - AI credits"><img width="36" height="36" alt="OpenAI" src="https://github.com/openai.png?size=72"></a>
  &nbsp;
  <a href="https://www.anthropic.com/?utm_source=gofiber&utm_medium=sponsor&utm_content=readme" title="Anthropic - AI credits"><img width="36" height="36" alt="Anthropic" src="https://github.com/anthropics.png?size=72"></a>
</p>

<!-- sponsors -->

### 📅 Monthly Sponsors

<table>
<tr><td valign="top"><strong>🔥 Fiber Guardian</strong></td><td><a href="https://www.coderabbit.ai/?utm_source=cr_org&amp;utm_medium=github" title="@coderabbitai"><img src="https://github.com/coderabbitai.png" width="50" alt="@coderabbitai" /></a></td></tr>
<tr><td valign="top"><strong>☕ Fiber Supporter</strong></td><td><a href="https://ndole.studio" title="@NdoleStudio"><img src="https://github.com/NdoleStudio.png" width="34" alt="@NdoleStudio" /></a></td></tr>
<tr><td valign="top"><strong>🪴 Fiber Friend</strong></td><td><a href="https://www.kamaslau.com/works?utm_source=github&amp;utm_medium=profile&amp;utm_campaign=always-on" title="@kamaslau"><img src="https://github.com/kamaslau.png" width="32" alt="@kamaslau" /></a>&nbsp;<a href="https://github.com/simonheisstpeter" title="@simonheisstpeter"><img src="https://github.com/simonheisstpeter.png" width="32" alt="@simonheisstpeter" /></a></td></tr>
</table>

### 🎁 One-time Sponsors

<table>
<tr><td valign="top"><strong>🪴 Fiber Friend</strong></td><td><a href="https://github.com/Gl1tchedPixzl" title="@Gl1tchedPixzl"><img src="https://github.com/Gl1tchedPixzl.png" width="26" alt="@Gl1tchedPixzl" /></a></td></tr>
</table>
<!-- sponsors -->
<!-- skip-docs -->

## License

BSD licensed. See the LICENSE file for details.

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

A `required` field that the decoder cannot set, such as an unexported one, is reported missing even when its key is sent, because the value would be lost.

In a slice of structs, a `required` field applies to every element that a key names. Given `Phones []Phone`, where `Phone` has a required `number`, sending only `phones.1.label=home` fails because `phones.1.number` is missing. `phones.0` is not checked, since no key names it.

A required slice can lead back to its element's own struct, such as `Kids []Tree` in `Tree`. Requiring it of every element would never end, so it is required only of the destination.

The supported field types in the struct are:

* bool
* float variants (float32, float64)
* int variants (int, int8, int16, int32, int64)
* string
* uint variants (uint, uint8, uint16, uint32, uint64)
* struct
* a type with a registered converter or an `encoding.TextUnmarshaler` implementation, whatever its kind, such as `net.IP` or a map type
* a pointer to one of the above types
* a slice or a pointer to a slice of one of the above types
* a map with string keys whose values are one of the non-struct types above, a type with a registered converter or an `encoding.TextUnmarshaler` implementation, or a pointer or slice of those (see below)

Unsupported types are simply ignored, however custom types can be registered to be converted.

### Custom converters

`RegisterConverter` takes a `func(string) reflect.Value` that returns an invalid `reflect.Value` when the input does not convert. The decoder then reports a `ConversionError` without a reason. To give one, register a `func(string) (reflect.Value, error)` with `RegisterConverterE` instead. A non-nil error fails the conversion, is kept in the `Err` field of the `ConversionError`, and ends its message. An error from an `encoding.TextUnmarshaler` is reported the same way. `ConversionError` unwraps to `Err`, so `errors.Is` and `errors.As` reach it.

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

A type has at most one converter, so registering either kind replaces the one before it. A registered converter takes priority over the type's `encoding.TextUnmarshaler` implementation, both for a single value and for each element of a slice.

Some fields are decoded as a whole from their own key, and a key below them is an unknown key:

* A struct with a converter or an `encoding.TextUnmarshaler` implementation. `link.host` is an unknown key.
* A multipart file field. `avatar.filename` is an unknown key. A `*multipart.FileHeader` field takes the first file of its key, as `FormFile` does, and a slice of them takes all.
* A slice type with a converter or an `encoding.TextUnmarshaler` implementation of its own, even a slice of structs. `recipients.0.address` is an unknown key.

In any other slice, the element type decides which key is read:

* A struct with a converter or an `encoding.TextUnmarshaler` implementation, or an array of structs that unmarshals itself, is decoded from the key naming its index, such as `emails.0`.
* Any other type that unmarshals itself, as in `[]net.IP`, is decoded from the field's own key, one element per value.

### Map fields

A map field is filled from keys of the form `<field>.<key>`, one map entry per key:

```go
type Filter struct {
    Attributes map[string]string   `schema:"attributes"` // attributes.colour=red
    Tags       map[string][]string `schema:"tags"`       // tags.size=m&tags.size=l
    Limits     map[string]int      `schema:"limits"`     // limits.max=10
}
```

The field name matches case-insensitively, like any other field. Everything after it is the map key, kept exactly as sent, so `attributes.a.b` gives the key `a.b`.

Each value is decoded as a field of the map's value type would be, so a map of single values takes the last of several values. An empty value adds no entry if the value type is a plain built-in type (a string, bool or number) and `ZeroEmpty` is not set. With any other value type, such as a slice, a pointer or a type with a converter or `encoding.TextUnmarshaler`, it adds an entry, decoded as such a field would be.

A nil map is allocated on first use, and entries are added to an existing one. A map type with a registered converter or an `encoding.TextUnmarshaler` implementation is decoded as a whole from the field's own key instead.

## Decoding key/value pairs

`DecodeValues` decodes values that arrive one key/value pair at a time, as those of a parsed query string do. It saves you from building the map that `Decode` takes:

```go
keys := []string{"name", "phone", "phone"}
values := []string{"Jane Doe", "555-5555", "555-0100"}

err := decoder.DecodeValues(&person, keys, values)
```

The two slices must be the same length, and `values[i]` is a value of the key `keys[i]`. A key given more than once has all of its values, in the order given, as it would in the map.

Multipart files go in as the last argument, as for `Decode`, and are decoded in the same pass. A file fills a required file field, but an empty list of files leaves it missing, like a key with no values.

Because a map has no order, the files' keys are decoded first, in sorted order. When several keys name one file field, such as `Avatar` and `avatar`, the last in that order wins, here `avatar`. A slice field gets that key's files only, as a text slice gets only the values of the last of its keys. If a key has both files and pairs, the files replace the pairs' values, as in `Decode`.

## Exact names

By default, a key names a field in any case, and it can also reach a promoted field through the name of the struct it is embedded in (`Embedded.name`).

Two fields of a struct can have names that differ only in case, such as `id` and `ID`. A key spelled exactly like one of them names that field, and any other spelling, such as `Id`, names the first. If two embedded structs promote such fields from the same depth, any other spelling names neither.

A field of the struct itself shadows promoted fields in any case. With a field `Name` beside an embedded struct that has a field tagged `name`, the key `name` names the outer field.

`ExactNames(true)` makes matching strict:

* A field with a name in its tag matches only that name as written. Nested names are joined by dots, as in `auth.token`, `items.0.token` and `meta.key`.
* A field without a name in its tag still matches its Go name in any case.
* A promoted field matches only its own name.
* A slice index matches only in plain digits: `items.0`, not `items.00`.
* A field shadows an embedded struct of its name. With a field tagged `auth` beside an embedded `Auth`, `auth.other` is an unknown key.

A key in another spelling, such as `Token` for a field tagged `token`, is an unknown key. It is reported unless `IgnoreUnknownKeys` is set, and it fills no required field.

## Limits

Keys usually come from a client, so the decoder limits what they can make it allocate:

* A key may name at most 64 fields.
* A slice index may be at most 1000, or `MaxSize` if that is lower.
* One call may allocate at most 8 MiB, its budget, counted as described below.

A key past a limit is not decoded. It is reported under its own name in the returned `MultiError`, even when `IgnoreUnknownKeys` is set. Whatever it allocated on its way stays: a nil pointer on its path, or one to the slice it decodes, can be left pointing to a zero value, and a slice on its path can be left grown. What a key allocates counts even when the key then fails or is refused, so it can leave later keys in the call without room.

### What counts toward the budget

* The values behind nil pointers on a key's path.
* Slices grown by index. Each growth counts the capacity it reserves or, for an array the call grew before, the capacity it adds.
* Slices of a plain built-in type (a string, bool or number) decoded from values. Each value counts as an element, and so does each comma in one, except in strings. Empty items are dropped unless `ZeroEmpty` is set. If that leaves at least half of the elements and more than 4 KiB unfilled, the items kept are copied to a slice of their own and count again.
* Any other slice decoded from values. It grows as values are accepted, and each growth counts. The value behind each pointer element counts too.
* What a map value allocates (the value behind a pointer or a slice's array), as it would for a field.
* Defaults in structs reached through a pointer, since keys choose how many of those there are. This covers the value behind a nil embedded pointer and the slice or pointer that a `default` sets.
* Defaults in the slice elements the decoder makes. Each allocation counts as at least 64 bytes toward the key that names the element, and the key is refused if they do not fit. A slice that holds such elements by value also counts about 210 bytes, once, when a call grows it.
* Required fields in slice elements. An element whose struct has them counts about 120 bytes more once a key names it, and each required key reported missing in one counts about 130 bytes beyond its length. Past the budget, the rest of those go unreported, but a call that misses one still returns an error.

File fields are not counted, nor is a map's own storage, which holds its keys and the values themselves. The defaults of the destination's own fields are never counted either.

### Defaults behind pointers

These defaults count for every struct behind a pointer, even one that was in the destination before the call. Another decoder may have filled it from the same request, which makes it the client's choice too. A destination you built yourself therefore gets at most one budget's worth of such defaults.

The first default that the budget refuses is reported as `default-<field>`. From then on the decoder follows no further pointer and allocates nothing more behind one. It still sets the defaults there that allocate nothing, and all of the destination's own.

### How slices grow

A slice that a call grows by index grows geometrically where the budget allows, including one in a slice element. A field of the destination does so from its first growth. Any other slice first grows to exactly the index plus one, and geometrically from its second growth on.

## Setting defaults

It is possible to set default values when decoding by using the `default` tag option. The value of `default` is applied when a field has a zero value, a pointer has a nil value, or a slice is empty.

```go
type Person struct {
    Phone string `schema:"phone,default:+123456"`          // custom name
    Age int     `schema:"age,default:21"`
	Admin bool    `schema:"admin,default:false"`
	Balance float64 `schema:"balance,default:10.0"`
    Friends []string `schema:"friends,default:john|bob"`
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
> The default is applied only when the field's key is missing from the source. A key that names the field, in any spelling the decoder accepts, keeps its decoded value even if it is the zero value: `balance=0.0` and `Balance=0.0` both leave `Balance` at `0`. This also holds for fields behind a pointer and for fields promoted from an embedded struct, with or without the struct's name in the key. Use a pointer only when the handler itself needs to tell "not sent" from "sent as zero" after decoding.

### Defaults in slice elements

An element of a slice of structs that the decoder makes takes its defaults when a key first names it, before the keys below it are decoded. The embedded pointers it promotes fields through are allocated at the same time. This applies to the element that `lines.2.sku` names, and to a nil pointer element that a key names.

Other elements get no defaults:

* An element no key names, such as one that a higher index leaves in between, stays zero, because one key can add a thousand of them. A nil pointer element no key names stays nil.
* The elements the caller's slice held before keep what they hold.
* An element that decodes itself is set whole by its key.

No struct behind a pointer in an element gets defaults either.

A value that a key sends replaces the default, even the zero value, so `lines.0.qty=0` leaves `Qty` at `0`. An empty value sets nothing unless `ZeroEmpty` is set, so it leaves an element's default in place. In the destination's own fields it is different: any key that names the field holds its default back.

What the defaults allocate in an element counts toward the call's [budget](#limits), each allocation as at least 64 bytes. A key whose element has no room for them is refused.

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
<tr><td valign="top"><strong>🪴 Fiber Friend</strong></td><td><a href="https://www.kamaslau.com/works?utm_source=github&amp;utm_medium=profile&amp;utm_campaign=always-on" title="@kamaslau"><img src="https://github.com/kamaslau.png" width="32" alt="@kamaslau" /></a></td></tr>
</table>

### 🎁 One-time Sponsors

<table>
<tr><td valign="top"><strong>🪴 Fiber Friend</strong></td><td><a href="https://github.com/Gl1tchedPixzl" title="@Gl1tchedPixzl"><img src="https://github.com/Gl1tchedPixzl.png" width="26" alt="@Gl1tchedPixzl" /></a></td></tr>
</table>
<!-- sponsors -->
<!-- skip-docs -->

## License

BSD licensed. See the LICENSE file for details.
